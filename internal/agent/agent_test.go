package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type sentMsg struct{ team, channel, thread, text string }

type fakeBackend struct {
	mu       sync.Mutex
	ws       []Workspace
	channels map[string]Channel
	users    map[string]string
	sent     []sentMsg
	drafts   []sentMsg
	sendErr  error
}

func newFake() *fakeBackend {
	return &fakeBackend{
		ws: []Workspace{{TeamID: "T1", TeamName: "Acme", UserID: "UME"}},
		channels: map[string]Channel{
			"C1": {ID: "C1", Name: "general", Type: ConvChannel},
			"D1": {ID: "D1", Name: "alice", Type: ConvDM, UserID: "UA"},
			"G1": {ID: "G1", Name: "trio", Type: ConvGroupDM},
		},
		users: map[string]string{"UA": "alice", "UB": "bob", "UME": "me"},
	}
}

func (f *fakeBackend) Workspaces() []Workspace { return f.ws }
func (f *fakeBackend) Channel(_ context.Context, _, id string) (Channel, error) {
	ch, ok := f.channels[id]
	if !ok {
		return Channel{}, errors.New("channel_not_found")
	}
	return ch, nil
}
func (f *fakeBackend) Channels(context.Context, string) ([]Channel, error) {
	return []Channel{f.channels["C1"], f.channels["D1"]}, nil
}
func (f *fakeBackend) UserName(_ context.Context, _, id string) (string, error) {
	return f.users[id], nil
}
func (f *fakeBackend) History(_ context.Context, _, _, _ string, limit int) ([]Message, error) {
	return []Message{{TS: "2.0", Text: "b"}, {TS: "1.0", Text: "a"}}[:min(limit, 2)], nil
}
func (f *fakeBackend) Replies(context.Context, string, string, string) ([]Message, error) {
	return []Message{{TS: "1.0", Text: "root"}}, nil
}
func (f *fakeBackend) Send(_ context.Context, team, channel, thread, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.sent = append(f.sent, sentMsg{team, channel, thread, text})
	return "9.9", nil
}
func (f *fakeBackend) SaveDraft(_ context.Context, team, channel, thread, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drafts = append(f.drafts, sentMsg{team, channel, thread, text})
	return "Dr1", nil
}
func (f *fakeBackend) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// client drives one Serve over an in-memory pipe.
type client struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
}

func dial(t *testing.T, h *Hub, opt ServeOptions) *client {
	t.Helper()
	cr, cw := io.Pipe() // commands: test -> hub
	er, ew := io.Pipe() // lines: hub -> test
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = h.Serve(ctx, cr, ew, opt)
		ew.Close()
	}()
	c := &client{t: t, in: cw, out: bufio.NewScanner(er)}
	hello := c.next()
	if hello["type"] != TypeHello {
		t.Fatalf("first line = %v, want hello", hello)
	}
	return c
}

func (c *client) next() map[string]any {
	c.t.Helper()
	got := make(chan map[string]any, 1)
	go func() {
		if !c.out.Scan() {
			got <- nil
			return
		}
		var m map[string]any
		if err := json.Unmarshal(c.out.Bytes(), &m); err != nil {
			c.t.Errorf("line is not JSON: %q", c.out.Text())
		}
		got <- m
	}()
	select {
	case m := <-got:
		if m == nil {
			c.t.Fatal("connection closed while waiting for a line")
		}
		return m
	case <-time.After(3 * time.Second):
		c.t.Fatal("timed out waiting for a line")
		return nil
	}
}

func (c *client) do(cmd string) map[string]any {
	c.t.Helper()
	if _, err := io.WriteString(c.in, cmd+"\n"); err != nil {
		c.t.Fatalf("write: %v", err)
	}
	for {
		m := c.next()
		if m["type"] == TypeResult {
			return m
		}
	}
}

func startHub(t *testing.T, cfg Config, b Backend) *Hub {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	h := NewHub("headless", cfg, b)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx)
	return h
}

func dmRule() Config {
	return Config{
		Drafts: DraftConfig{Enabled: true},
		Send: SendConfig{Enabled: true, Rules: []Rule{
			{Name: "alice-dm", Users: []string{"UA"}, Kinds: []string{"dm"}},
			{Name: "mentions-general", Channels: []string{"C1"}, Kinds: []string{"mention"}},
		}},
	}
}

func TestValidateRejectsRuleThatMatchesEverything(t *testing.T) {
	cfg := Config{Send: SendConfig{Enabled: true, Rules: []Rule{{Name: "oops"}}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("a rule with no channels, users or kinds must be rejected")
	}
	cfg = Config{Send: SendConfig{Rules: []Rule{{Kinds: []string{"dms"}}}}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unknown kind") {
		t.Fatalf("unknown kind: err = %v", err)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		conv             ConvType
		ts, thread, text string
		want             string
	}{
		{ConvDM, "1", "", "hi", "dm"},
		{ConvGroupDM, "1", "", "hi", "group_dm"},
		{ConvChannel, "1", "", "hi <@UME>", "channel mention"},
		{ConvPrivate, "2", "1", "re", "channel thread"},
		{ConvChannel, "1", "1", "root of a thread", "channel"},
		{ConvChannel, "1", "", "<!here> lunch", "channel"},
		{ConvChannel, "1", "", "<@UMEX> not me", "channel"},
		{ConvChannel, "1", "", "<@UME|me> labeled", "channel mention"},
	}
	for _, c := range cases {
		var got []string
		for _, k := range Classify(c.conv, c.ts, c.thread, c.text, "UME") {
			got = append(got, string(k))
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("Classify(%s,%q,%q,%q) = %v, want %s", c.conv, c.ts, c.thread, c.text, got, c.want)
		}
	}
}

func TestReplyThread(t *testing.T) {
	if got := ReplyThread(ConvDM, "5", ""); got != "" {
		t.Errorf("DM top-level reply thread = %q, want the conversation itself", got)
	}
	if got := ReplyThread(ConvChannel, "5", ""); got != "5" {
		t.Errorf("channel reply thread = %q, want a thread under the message", got)
	}
	if got := ReplyThread(ConvDM, "5", "3"); got != "3" {
		t.Errorf("reply inside a thread = %q, want that thread", got)
	}
}

func TestDefaultConfigIsReadOnly(t *testing.T) {
	b := newFake()
	h := startHub(t, Config{}, b)
	c := dial(t, h, ServeOptions{Subscribe: true})

	h.Message(Incoming{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: "1.0", Text: "hello"})
	ev := c.next()
	if ev["type"] != TypeMessage || ev["can_reply"] != nil {
		t.Fatalf("event = %v, want a message that cannot be replied to", ev)
	}
	if ev["user_name"] != "alice" || ev["channel_type"] != "dm" {
		t.Errorf("event not enriched: %v", ev)
	}

	r := c.do(`{"id":"1","cmd":"send","channel_id":"D1","in_reply_to":"1.0","text":"hi"}`)
	if r["error"] != ErrSendDisabled {
		t.Errorf("send error = %v, want %s", r["error"], ErrSendDisabled)
	}
	r = c.do(`{"cmd":"draft","channel_id":"D1","text":"hi"}`)
	if r["error"] != ErrDraftsDisabled {
		t.Errorf("draft error = %v, want %s", r["error"], ErrDraftsDisabled)
	}
	if b.sentCount() != 0 || len(b.drafts) != 0 {
		t.Fatal("a read-only endpoint wrote to Slack")
	}
	// Reading still works.
	r = c.do(`{"id":"h","cmd":"history","channel_id":"C1","limit":1}`)
	if r["ok"] != true || r["id"] != "h" || len(r["data"].([]any)) != 1 {
		t.Errorf("history = %v", r)
	}
}

func TestSendPolicy(t *testing.T) {
	b := newFake()
	h := startHub(t, dmRule(), b)
	c := dial(t, h, ServeOptions{Subscribe: true})

	msgs := []Incoming{
		{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: "1.0", Text: "ping"},                            // allowed: alice DM
		{TeamID: "T1", ChannelID: "G1", UserID: "UA", TS: "2.0", Text: "group"},                           // not a dm
		{TeamID: "T1", ChannelID: "C1", UserID: "UB", TS: "3.0", Text: "hey <@UME>"},                      // allowed: mention in C1
		{TeamID: "T1", ChannelID: "C1", UserID: "UB", TS: "4.0", Text: "no mention"},                      // not allowed
		{TeamID: "T1", ChannelID: "D1", UserID: "UME", TS: "5.0", Text: "mine"},                           // self
		{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: "6.0", Text: "joined", Subtype: "channel_join"}, // system
		{TeamID: "T1", ChannelID: "C1", BotID: "B1", Username: "ci", TS: "7.0", Text: "<@UME> build", Subtype: "bot_message"},
	}
	wantReply := []bool{true, false, true, false, false, false, false}
	for i, m := range msgs {
		h.Message(m)
		ev := c.next()
		if got := ev["can_reply"] == true; got != wantReply[i] {
			t.Errorf("message %s: can_reply = %v, want %v (%v)", m.TS, got, wantReply[i], ev)
		}
	}

	send := func(channel, ts string) map[string]any {
		return c.do(`{"cmd":"send","channel_id":"` + channel + `","in_reply_to":"` + ts + `","text":"ok"}`)
	}
	if r := send("D1", "1.0"); r["ok"] != true {
		t.Fatalf("allowed DM reply refused: %v", r)
	}
	if r := send("D1", "1.0"); r["error"] != ErrAlreadyReplied {
		t.Errorf("second reply error = %v, want %s", r["error"], ErrAlreadyReplied)
	}
	if r := send("G1", "2.0"); r["error"] != ErrNotAllowed {
		t.Errorf("group DM error = %v, want %s", r["error"], ErrNotAllowed)
	}
	if r := send("C1", "3.0"); r["ok"] != true {
		t.Fatalf("allowed mention reply refused: %v", r)
	}
	if r := send("C1", "4.0"); r["error"] != ErrNotAllowed {
		t.Errorf("plain channel message error = %v, want %s", r["error"], ErrNotAllowed)
	}
	if r := send("D1", "5.0"); r["error"] != ErrSelfMessage {
		t.Errorf("self message error = %v, want %s", r["error"], ErrSelfMessage)
	}
	if r := send("D1", "6.0"); r["error"] != ErrNotAllowed {
		t.Errorf("system notice error = %v, want %s", r["error"], ErrNotAllowed)
	}
	if r := send("C1", "7.0"); r["error"] != ErrNotAllowed {
		t.Errorf("bot message error = %v, want %s", r["error"], ErrNotAllowed)
	}
	if r := send("C1", "99.0"); r["error"] != ErrUnknownTrigger {
		t.Errorf("never-seen message error = %v, want %s", r["error"], ErrUnknownTrigger)
	}
	if r := c.do(`{"cmd":"send","channel_id":"D1","text":"ok"}`); r["error"] != ErrNoTrigger {
		t.Errorf("missing in_reply_to error = %v, want %s", r["error"], ErrNoTrigger)
	}

	want := []sentMsg{
		{"T1", "D1", "", "ok"},    // DM: in the conversation itself
		{"T1", "C1", "3.0", "ok"}, // channel: threaded under the trigger
	}
	if len(b.sent) != len(want) {
		t.Fatalf("sent = %v, want %v", b.sent, want)
	}
	for i := range want {
		if b.sent[i] != want[i] {
			t.Errorf("sent[%d] = %v, want %v", i, b.sent[i], want[i])
		}
	}
}

func TestChangedMessageIsNeverATrigger(t *testing.T) {
	b := newFake()
	h := startHub(t, dmRule(), b)
	c := dial(t, h, ServeOptions{Subscribe: true})
	h.Message(Incoming{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: "1.0", Text: "edited", Changed: true, Edited: true})
	if ev := c.next(); ev["can_reply"] == true || ev["changed"] != true {
		t.Fatalf("changed event = %v", ev)
	}
	r := c.do(`{"cmd":"send","channel_id":"D1","in_reply_to":"1.0","text":"ok"}`)
	if r["error"] != ErrUnknownTrigger {
		t.Errorf("error = %v, want %s", r["error"], ErrUnknownTrigger)
	}
}

func TestFailedSendCanBeRetried(t *testing.T) {
	b := newFake()
	b.sendErr = errors.New("ratelimited")
	h := startHub(t, dmRule(), b)
	c := dial(t, h, ServeOptions{Subscribe: true})
	h.Message(Incoming{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: "1.0", Text: "ping"})
	c.next()
	cmd := `{"cmd":"send","channel_id":"D1","in_reply_to":"1.0","text":"ok"}`
	if r := c.do(cmd); r["error"] != ErrBackend {
		t.Fatalf("error = %v, want %s", r["error"], ErrBackend)
	}
	b.mu.Lock()
	b.sendErr = nil
	b.mu.Unlock()
	if r := c.do(cmd); r["ok"] != true {
		t.Fatalf("retry after a failed send refused: %v", r)
	}
	if len(h.sent) != 1 {
		t.Errorf("rate window holds %d sends, want 1 (the failed one must not count)", len(h.sent))
	}
}

func TestRateLimit(t *testing.T) {
	b := newFake()
	cfg := dmRule()
	cfg.Send.MaxPerHour = 2
	h := startHub(t, cfg, b)
	now := time.Unix(1_800_000_000, 0)
	h.now = func() time.Time { return now }
	c := dial(t, h, ServeOptions{Subscribe: true})
	for _, ts := range []string{"1.0", "2.0", "3.0"} {
		h.Message(Incoming{TeamID: "T1", ChannelID: "D1", UserID: "UA", TS: ts, Text: "ping"})
		c.next()
	}
	send := func(ts string) map[string]any {
		return c.do(`{"cmd":"send","channel_id":"D1","in_reply_to":"` + ts + `","text":"ok"}`)
	}
	if send("1.0")["ok"] != true || send("2.0")["ok"] != true {
		t.Fatal("first two sends should pass")
	}
	if r := send("3.0"); r["error"] != ErrRateLimited {
		t.Fatalf("third send error = %v, want %s", r["error"], ErrRateLimited)
	}
	now = now.Add(61 * time.Minute)
	if r := send("3.0"); r["ok"] != true {
		t.Fatalf("send after the window passed refused: %v", r)
	}
}

func TestDraftAndReadCommands(t *testing.T) {
	b := newFake()
	h := startHub(t, dmRule(), b)
	c := dial(t, h, ServeOptions{})
	if r := c.do(`{"cmd":"draft","channel_id":"C1","thread_ts":"3.0","text":"wip"}`); r["ok"] != true {
		t.Fatalf("draft: %v", r)
	}
	if len(b.drafts) != 1 || b.drafts[0] != (sentMsg{"T1", "C1", "3.0", "wip"}) {
		t.Errorf("drafts = %v", b.drafts)
	}
	for _, cmd := range []string{
		`{"cmd":"ping"}`, `{"cmd":"workspaces"}`, `{"cmd":"policy"}`, `{"cmd":"channels"}`,
		`{"cmd":"channel","channel_id":"C1"}`, `{"cmd":"user","user_id":"UA"}`,
		`{"cmd":"replies","channel_id":"C1","thread_ts":"1.0"}`,
	} {
		if r := c.do(cmd); r["ok"] != true {
			t.Errorf("%s -> %v", cmd, r)
		}
	}
	if r := c.do(`{"cmd":"nope"}`); r["error"] != ErrUnknownCommand {
		t.Errorf("unknown command error = %v", r["error"])
	}
	if r := c.do(`not json`); r["error"] != ErrBadJSON {
		t.Errorf("bad json error = %v", r["error"])
	}
	if r := c.do(`{"cmd":"history","team_id":"T9","channel_id":"C1"}`); r["error"] != ErrUnknownTeam {
		t.Errorf("unknown team error = %v", r["error"])
	}
	if r := c.do(`{"cmd":"history"}`); r["error"] != ErrBadArgument {
		t.Errorf("missing channel error = %v", r["error"])
	}
}

func TestSubscribeGatesEvents(t *testing.T) {
	b := newFake()
	h := startHub(t, Config{}, b)
	c := dial(t, h, ServeOptions{})
	h.Message(Incoming{TeamID: "T1", ChannelID: "C1", UserID: "UB", TS: "1.0", Text: "before"})
	// The ping answer arriving first proves the message was not sent:
	// Run handles events in order and ping is answered after it.
	time.Sleep(50 * time.Millisecond)
	if r := c.do(`{"cmd":"subscribe"}`); r["ok"] != true {
		t.Fatalf("subscribe: %v", r)
	}
	h.Message(Incoming{TeamID: "T1", ChannelID: "C1", UserID: "UB", TS: "2.0", Text: "after"})
	h.Reaction(true, "T1", "C1", "2.0", "UA", "eyes")
	h.MessageDeleted("T1", "C1", "2.0")
	h.Connection("T1", false)
	wantTypes := []string{TypeMessage, TypeReactionAdded, TypeMessageDeleted, TypeDisconnected}
	for i, want := range wantTypes {
		ev := c.next()
		if ev["type"] != want {
			t.Fatalf("event %d = %v, want type %s", i, ev, want)
		}
		if i == 0 && ev["text"] != "after" {
			t.Fatalf("got the message sent before subscribe: %v", ev)
		}
	}
}

func TestSlowReaderGetsOverflowNotice(t *testing.T) {
	c := &conn{out: make(chan []byte, 1), dead: make(chan struct{})}
	c.offer([]byte("a"))
	c.offer([]byte("b"))
	c.offer([]byte("c"))
	if got := c.dropped.Load(); got != 2 {
		t.Fatalf("dropped = %d, want 2", got)
	}
}

func TestUnknownChannelFallsBackToIDPrefix(t *testing.T) {
	b := newFake()
	cfg := Config{Send: SendConfig{Enabled: true, Rules: []Rule{{Kinds: []string{"dm"}}}}}
	h := startHub(t, cfg, b)
	c := dial(t, h, ServeOptions{Subscribe: true})
	h.Message(Incoming{TeamID: "T1", ChannelID: "D404", UserID: "UA", TS: "1.0", Text: "hi"})
	if ev := c.next(); ev["channel_type"] != "dm" || ev["can_reply"] != true {
		t.Errorf("D-prefixed unknown channel: %v", ev)
	}
	h.Message(Incoming{TeamID: "T1", ChannelID: "C404", UserID: "UA", TS: "2.0", Text: "hi"})
	if ev := c.next(); ev["channel_type"] != "channel" || ev["can_reply"] == true {
		t.Errorf("unknown channel must not be treated as a DM: %v", ev)
	}
}

func TestSocketOneShotCommandGetsItsAnswer(t *testing.T) {
	b := newFake()
	h := startHub(t, Config{}, b)
	// Not t.TempDir(): with this test's name in it the path passes the
	// ~104-byte sun_path limit on macOS and bind fails. The control
	// socket's tests avoid it the same way (shortSocketPath, cmd/slk).
	dir, err := os.MkdirTemp("", "slkagent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "agent.sock")
	ln, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ServeListener(ctx, ln)

	if _, err := ListenUnix(path); !errors.Is(err, ErrSocketInUse) {
		t.Fatalf("second listener err = %v, want ErrSocketInUse", err)
	}

	nc, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer nc.Close()
	io.WriteString(nc, `{"id":"w","cmd":"workspaces"}`+"\n")
	nc.(*net.UnixConn).CloseWrite() // like `nc -U`: send, then half-close
	nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	data, err := io.ReadAll(nc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"hello"`) || !strings.Contains(lines[1], `"id":"w"`) {
		t.Fatalf("lines = %q, want hello then the result", lines)
	}

	// A stale socket file (no listener) is replaced.
	cancel()
	time.Sleep(50 * time.Millisecond)
	ln2, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("listen over stale socket: %v", err)
	}
	ln2.Close()
}
