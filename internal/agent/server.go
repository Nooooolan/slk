package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// outBuffer is how many lines may wait for a slow reader before
	// events are dropped for that connection.
	outBuffer = 512
	// maxLine bounds one command line.
	maxLine = 1 << 20
)

// ErrSocketInUse means another slk is already serving the agent socket.
var ErrSocketInUse = errors.New("agent socket is in use by another slk")

type conn struct {
	subscribed atomic.Bool
	dropped    atomic.Int64

	mu     sync.RWMutex
	closed bool
	out    chan []byte
	// dead is closed when the writer has stopped, so a blocked result
	// send does not wait forever on a peer that went away.
	dead chan struct{}
}

// offer queues an event line without blocking; a full buffer drops it.
func (c *conn) offer(line []byte) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return
	}
	select {
	case c.out <- line:
	default:
		c.dropped.Add(1)
	}
}

// push queues a line that must not be dropped (hello, a result).
func (c *conn) push(ctx context.Context, line []byte) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return
	}
	select {
	case c.out <- line:
	case <-c.dead:
	case <-ctx.Done():
	}
}

func (c *conn) closeOut() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.out)
	}
}

// ServeOptions configures one connection.
type ServeOptions struct {
	// Subscribe starts the connection already receiving events. The
	// socket leaves it off so a one-shot command gets just its answer.
	Subscribe bool
	// KeepOpen keeps writing events after the reader hits EOF. Stdio
	// needs it: a daemon's stdin is often /dev/null.
	KeepOpen bool
}

// Serve speaks the protocol on r/w until ctx is done, the peer stops
// reading, or (without KeepOpen) the peer stops writing. Lines already
// queued when the peer stops writing are still delivered.
func (h *Hub) Serve(ctx context.Context, r io.Reader, w io.Writer, opt ServeOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c := &conn{out: make(chan []byte, outBuffer), dead: make(chan struct{})}
	c.subscribed.Store(opt.Subscribe)

	h.mu.Lock()
	h.conns[c] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.conns, c)
		h.mu.Unlock()
	}()

	writeErr := make(chan error, 1)
	go func() {
		defer close(c.dead)
		bw := bufio.NewWriter(w)
		emit := func(line []byte) error {
			if _, err := bw.Write(line); err != nil {
				return err
			}
			if err := bw.WriteByte('\n'); err != nil {
				return err
			}
			return bw.Flush()
		}
		for line := range c.out {
			if n := c.dropped.Swap(0); n > 0 {
				over, _ := json.Marshal(Event{Type: TypeOverflow, Dropped: n})
				if err := emit(over); err != nil {
					writeErr <- err
					return
				}
			}
			if err := emit(line); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()

	hello, _ := json.Marshal(h.hello())
	c.push(ctx, hello)

	readDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), maxLine)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var cmd Command
			var res Result
			if err := json.Unmarshal(line, &cmd); err != nil {
				res = Result{Type: TypeResult, Error: ErrBadJSON, Message: err.Error()}
			} else {
				res = h.execute(ctx, c, cmd)
			}
			out, err := json.Marshal(res)
			if err != nil {
				out, _ = json.Marshal(fail(cmd, ErrBackend, "result could not be encoded"))
			}
			c.push(ctx, out)
		}
		readDone <- sc.Err()
	}()

	select {
	case <-ctx.Done():
		c.closeOut()
		return ctx.Err()
	case err := <-writeErr:
		c.closeOut()
		return err
	case err := <-readDone:
		if opt.KeepOpen && err == nil {
			select {
			case <-ctx.Done():
				c.closeOut()
				return ctx.Err()
			case werr := <-writeErr:
				c.closeOut()
				return werr
			}
		}
		// Let the writer drain what the reader queued, then stop.
		c.closeOut()
		if werr := <-writeErr; werr != nil {
			return werr
		}
		return err
	}
}

// ListenUnix opens the agent socket at path, owner-only. A socket file
// nothing answers on (left by a killed process) is replaced; one a live
// process answers on is left alone and ErrSocketInUse is returned.
func ListenUnix(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating agent socket dir: %w", err)
	}
	if probe, err := net.DialTimeout("unix", path, 500*time.Millisecond); err == nil {
		probe.Close()
		return nil, ErrSocketInUse
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("removing stale agent socket: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on agent socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("restricting agent socket: %w", err)
	}
	return ln, nil
}

// ServeListener accepts connections on ln until ctx is done, then
// closes ln and every open connection.
func (h *Hub) ServeListener(ctx context.Context, ln net.Listener) {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				<-cctx.Done()
				nc.Close()
			}()
			_ = h.Serve(cctx, nc, nc, ServeOptions{})
		}()
	}
}
