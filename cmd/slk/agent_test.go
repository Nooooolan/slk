package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slack-go/slack"

	"github.com/gammons/slk/internal/agent"
	"github.com/gammons/slk/internal/config"
	slackclient "github.com/gammons/slk/internal/slack"
)

func TestLoadAgentConfigMissingFileIsReadOnly(t *testing.T) {
	cfg, err := loadAgentConfig(filepath.Join(t.TempDir(), "agent.toml"))
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if cfg.Send.Enabled || cfg.Drafts.Enabled || cfg.TUISocket {
		t.Fatalf("default config is not read-only: %+v", cfg)
	}
}

func TestLoadAgentConfigParsesRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	body := `
tui_socket = true

[drafts]
enabled = true

[send]
enabled = true
max_per_hour = 5

[[send.rules]]
name = "boss-dm"
users = ["U01"]
kinds = ["dm"]

[[send.rules]]
team = "T9"
channels = ["C1", "C2"]
kinds = ["mention", "thread"]
allow_bots = true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadAgentConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.TUISocket || !cfg.Drafts.Enabled || !cfg.Send.Enabled || cfg.Send.MaxPerHour != 5 {
		t.Errorf("scalars not read: %+v", cfg)
	}
	if len(cfg.Send.Rules) != 2 {
		t.Fatalf("rules = %d, want 2", len(cfg.Send.Rules))
	}
	r := cfg.Send.Rules[1]
	if r.Team != "T9" || len(r.Channels) != 2 || len(r.Kinds) != 2 || !r.AllowBots {
		t.Errorf("second rule = %+v", r)
	}
	// The parsed policy behaves as written.
	if name, ok := cfg.Allow(agent.Subject{TeamID: "T1", ChannelID: "D1", UserID: "U01", Kinds: []agent.Kind{agent.KindDM}}); !ok || name != "boss-dm" {
		t.Errorf("boss DM: rule=%q ok=%v", name, ok)
	}
	if _, ok := cfg.Allow(agent.Subject{TeamID: "T1", ChannelID: "C1", UserID: "U02", Kinds: []agent.Kind{agent.KindChannel, agent.KindMention}}); ok {
		t.Error("a rule limited to team T9 matched team T1")
	}
}

func TestLoadAgentConfigRejectsBadPolicy(t *testing.T) {
	for name, body := range map[string]string{
		"syntax":       "[send\nenabled = true",
		"empty rule":   "[send]\nenabled = true\n[[send.rules]]\nname = \"all\"\n",
		"unknown kind": "[[send.rules]]\nkinds = [\"direct\"]\n",
	} {
		path := filepath.Join(t.TempDir(), "agent.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadAgentConfig(path); err == nil {
			t.Errorf("%s: a bad policy file loaded without error", name)
		}
	}
}

func TestParseAgentArgs(t *testing.T) {
	opts, err := parseAgentArgs([]string{"--workspace", "acme, T2", "--no-stdio"}, io.Discard)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if strings.Join(opts.Workspaces, "|") != "acme|T2" || !opts.NoStdio {
		t.Errorf("opts = %+v", opts)
	}
	if _, err := parseAgentArgs([]string{"extra"}, io.Discard); !errors.Is(err, errAgentUsage) {
		t.Errorf("positional argument: err = %v, want errAgentUsage", err)
	}
	if _, err := parseAgentArgs([]string{"--help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("--help: err = %v, want flag.ErrHelp", err)
	}
}

func TestSelectAgentTokens(t *testing.T) {
	tokens := []config.OrderedToken{
		{Token: slackclient.Token{TeamID: "T1", TeamName: "Acme"}, Slug: "acme"},
		{Token: slackclient.Token{TeamID: "T2", TeamName: "Side"}, Slug: "side"},
	}
	all, err := selectAgentTokens(tokens, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("no filter: %v, %v", all, err)
	}
	one, err := selectAgentTokens(tokens, []string{"SIDE"})
	if err != nil || len(one) != 1 || one[0].TeamID != "T2" {
		t.Fatalf("by slug: %v, %v", one, err)
	}
	if _, err := selectAgentTokens(tokens, []string{"nope"}); err == nil {
		t.Error("unknown workspace selected without error")
	}
	if _, err := selectAgentTokens(nil, nil); err == nil {
		t.Error("no workspaces configured must be an error")
	}
}

func TestAgentConvType(t *testing.T) {
	mk := func(im, mpim, private bool) slack.Channel {
		var ch slack.Channel
		ch.IsIM, ch.IsMpIM, ch.IsPrivate = im, mpim, private
		return ch
	}
	cases := []struct {
		ch   slack.Channel
		want agent.ConvType
	}{
		{mk(true, false, true), agent.ConvDM},
		// Slack marks a group DM private too; it must stay a group DM.
		{mk(false, true, true), agent.ConvGroupDM},
		{mk(false, false, true), agent.ConvPrivate},
		{mk(false, false, false), agent.ConvChannel},
	}
	for _, c := range cases {
		if got := agentConvType(c.ch); got != c.want {
			t.Errorf("agentConvType(im=%v mpim=%v private=%v) = %s, want %s", c.ch.IsIM, c.ch.IsMpIM, c.ch.IsPrivate, got, c.want)
		}
	}
}

// A handler built without a hub (every existing test, and a TUI with
// the endpoint off) must treat the agent hooks as no-ops.
func TestAgentHooksAreNoOpsWithoutHub(t *testing.T) {
	h := &rtmEventHandler{}
	h.agentMessage("C1", "U1", "1.0", "hi", "", "", false, false, nil, "", "")
	h.agentMessageDeleted("C1", "1.0")
	h.agentReaction(true, "C1", "1.0", "U1", "eyes")
	h.agentConnection(true)
}
