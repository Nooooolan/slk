package main

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"

	"github.com/slack-go/slack"

	"github.com/gammons/slk/internal/agent"
	"github.com/gammons/slk/internal/debuglog"
)

// startTUIAgent serves the agent protocol from the running TUI when
// agent.toml sets tui_socket. It returns the hub the workspace handlers
// publish to (nil when the endpoint is off, which makes every publish a
// no-op) and a closer for the socket.
//
// The TUI serves the socket only, never stdio: stdout is the screen.
// A headless `slk --agent` that already owns the socket wins; the TUI
// then runs without an endpoint, as a second TUI does with the control
// socket.
func startTUIAgent(ctx context.Context, router *workspaceRouter) (*agent.Hub, io.Closer) {
	policy, err := loadAgentConfig(agentConfigPath())
	if err != nil {
		debuglog.General("agent endpoint disabled: %v", err)
		return nil, nil
	}
	if !policy.TUISocket {
		return nil, nil
	}
	socket := agentSocketPath()
	ln, err := agent.ListenUnix(socket)
	if err != nil {
		if !errors.Is(err, agent.ErrSocketInUse) {
			debuglog.General("agent endpoint disabled: %v", err)
		}
		return nil, nil
	}
	hub := agent.NewHub("tui", policy, newAgentBackend(func() []agentClient {
		all := router.All()
		out := make([]agentClient, 0, len(all))
		for _, wctx := range all {
			if wctx == nil || wctx.Client == nil {
				continue
			}
			out = append(out, agentClient{teamName: wctx.TeamName, client: wctx.Client})
		}
		// router.All iterates a map; a stable order keeps hello and
		// the workspaces command the same from one call to the next.
		sort.Slice(out, func(i, j int) bool { return out[i].client.TeamID() < out[j].client.TeamID() })
		return out
	}))
	go hub.Run(ctx)
	go hub.ServeListener(ctx, ln)
	return hub, closerFunc(func() error {
		err := ln.Close()
		os.Remove(socket)
		return err
	})
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// The four methods below forward what the TUI's handler receives to the
// agent hub. Each is a no-op without a hub and never blocks: the hub
// queues and returns, so the WebSocket event owner is not held up by a
// slow agent.

func (h *rtmEventHandler) agentMessage(channelID, userID, ts, text, threadTS, subtype string, changed, edited bool, files []slack.File, botID, username string) {
	if h.agentHub == nil {
		return
	}
	h.agentHub.Message(agent.Incoming{
		TeamID:    h.workspaceID,
		ChannelID: channelID,
		UserID:    userID,
		BotID:     botID,
		Username:  username,
		TS:        ts,
		ThreadTS:  threadTS,
		Text:      text,
		Subtype:   subtype,
		Changed:   changed,
		Edited:    edited,
		Files:     agentFiles(files),
	})
}

func (h *rtmEventHandler) agentMessageDeleted(channelID, ts string) {
	if h.agentHub != nil {
		h.agentHub.MessageDeleted(h.workspaceID, channelID, ts)
	}
}

func (h *rtmEventHandler) agentReaction(added bool, channelID, ts, userID, emoji string) {
	if h.agentHub != nil {
		h.agentHub.Reaction(added, h.workspaceID, channelID, ts, userID, emoji)
	}
}

func (h *rtmEventHandler) agentConnection(connected bool) {
	if h.agentHub != nil {
		h.agentHub.Connection(h.workspaceID, connected)
	}
}
