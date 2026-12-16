package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gammons/slk/internal/agent"
	"github.com/gammons/slk/internal/config"
	"github.com/gammons/slk/internal/debuglog"
	slackclient "github.com/gammons/slk/internal/slack"
	"github.com/gammons/slk/internal/slackdesktop"
)

type agentOptions struct {
	// Workspaces limits the run to these workspaces (slug, team ID,
	// team name or domain); empty means all of them.
	Workspaces []string
	// NoStdio serves the socket only.
	NoStdio bool
}

var errAgentUsage = errors.New("usage")

func parseAgentArgs(args []string, output io.Writer) (agentOptions, error) {
	fs := flag.NewFlagSet("slk --agent", flag.ContinueOnError)
	fs.SetOutput(output)
	var opts agentOptions
	var workspaces string
	fs.StringVar(&workspaces, "workspace", "", "comma-separated workspaces to connect (slug, team ID, name or domain); default all")
	fs.BoolVar(&opts.NoStdio, "no-stdio", false, "serve the socket only; do not read commands from stdin or write events to stdout")
	fs.Usage = func() {
		fmt.Fprint(output, `Usage: slk --agent [flags]

Runs slk without the TUI and exposes Slack to another program as JSON
lines: events on stdout, commands on stdin, and the same protocol on a
unix socket. Read-only unless ~/.config/slk/agent.toml allows replies.
See wiki/Agent-Mode.md.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return agentOptions{}, err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return agentOptions{}, errAgentUsage
	}
	for _, w := range strings.Split(workspaces, ",") {
		if w = strings.TrimSpace(w); w != "" {
			opts.Workspaces = append(opts.Workspaces, w)
		}
	}
	return opts, nil
}

// selectAgentTokens returns the tokens to connect: every configured
// workspace, or the ones named. Names match as selectExportToken's do.
func selectAgentTokens(tokens []config.OrderedToken, want []string) ([]slackclient.Token, error) {
	if len(tokens) == 0 {
		return nil, errors.New("no workspaces configured; run 'slk --add-workspace' first")
	}
	if len(want) == 0 {
		out := make([]slackclient.Token, 0, len(tokens))
		for _, ot := range tokens {
			out = append(out, ot.Token)
		}
		return out, nil
	}
	out := make([]slackclient.Token, 0, len(want))
	for _, w := range want {
		tok, err := selectExportToken(tokens, w)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, nil
}

// runAgent is `slk --agent`: the headless mode. It connects the
// workspaces, starts their WebSockets with a handler that only feeds
// the agent hub, and serves the protocol on stdio and the agent socket
// until interrupted.
//
// Nothing here touches the terminal as a TUI would, the SQLite cache or
// the image pipeline. Stdout carries protocol lines only; everything
// meant for a person goes to stderr.
func runAgent(args []string) error {
	opts, err := parseAgentArgs(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	policy, err := loadAgentConfig(agentConfigPath())
	if err != nil {
		return err
	}

	store := slackclient.NewTokenStore(filepath.Join(xdgData(), "tokens"))
	stored, err := store.List()
	if err != nil {
		return fmt.Errorf("list tokens: %w", err)
	}
	cfg, _ := config.Load(filepath.Join(xdgConfig(), "config.toml")) // best-effort, as in exportChannel
	tokens, err := selectAgentTokens(config.OrderTokens(stored, cfg), opts.Workspaces)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	// xoxc tokens expire; refresh from the desktop app as the TUI does
	// at launch. remintTokens keeps the stored token on any failure.
	tokens = remintTokens(ctx, tokens, slackdesktop.Cookie, slackdesktop.Tokens, slackclient.MintToken, store.Save)

	var clients []agentClient
	for _, tok := range tokens {
		client := slackclient.NewClient(tok.AccessToken, tok.Cookie)
		seedVersionTS(client.Envelope(), cfg, tok.TeamID)
		if err := client.Connect(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "slk agent: skipping %s: %v\n", tok.TeamName, err)
			continue
		}
		clients = append(clients, agentClient{teamName: tok.TeamName, client: client})
		// Same refresh connectWorkspace starts, without saving the
		// result: the TUI's next launch writes it.
		go func() {
			rctx, cancel := context.WithTimeout(ctx, shouldReloadTimeout)
			defer cancel()
			ts, err := client.ShouldReload(rctx)
			if err != nil {
				debuglog.General("agent: shouldReload: %v", err)
				return
			}
			if env := client.Envelope(); env != nil {
				env.SetVersionTS(ts)
			}
		}()
	}
	if len(clients) == 0 {
		return errors.New("could not connect any workspace")
	}

	hub := agent.NewHub("headless", policy, newAgentBackend(func() []agentClient { return clients }))
	go hub.Run(ctx)
	for _, c := range clients {
		handler := &agentEventHandler{teamID: c.client.TeamID(), hub: hub}
		go slackclient.NewConnectionManager(c.client, handler).Run(ctx)
	}

	socket := agentSocketPath()
	ln, err := agent.ListenUnix(socket)
	switch {
	case err == nil:
		defer os.Remove(socket)
		go hub.ServeListener(ctx, ln)
	case opts.NoStdio:
		return err
	default:
		fmt.Fprintf(os.Stderr, "slk agent: socket disabled: %v\n", err)
		socket = ""
	}

	fmt.Fprintf(os.Stderr, "slk agent: %d workspace(s) connected; %s\n", len(clients), agentPolicySummary(policy))
	if socket != "" {
		fmt.Fprintf(os.Stderr, "slk agent: socket %s\n", socket)
	}

	if opts.NoStdio {
		<-ctx.Done()
		return nil
	}
	err = hub.Serve(ctx, os.Stdin, os.Stdout, agent.ServeOptions{Subscribe: true, KeepOpen: true})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func agentPolicySummary(p agent.Config) string {
	send := "read-only"
	if p.Send.Enabled {
		send = fmt.Sprintf("replies allowed by %d rule(s)", len(p.Send.Rules))
	}
	if p.Drafts.Enabled {
		send += ", drafts on"
	}
	return send
}
