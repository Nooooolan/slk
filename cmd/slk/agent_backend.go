package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/gammons/slk/internal/agent"
	slackclient "github.com/gammons/slk/internal/slack"
)

// agentClient is one connected workspace as the agent endpoint sees it.
type agentClient struct {
	teamName string
	client   *slackclient.Client
}

// agentBackend implements agent.Backend over the Slack clients. The
// headless mode and the TUI both use it; only where the client list
// comes from differs.
//
// It keeps its own small caches and never touches the SQLite cache or
// the TUI's name stores: those belong to the event owner and the UI,
// and an agent command runs on neither goroutine.
type agentBackend struct {
	// clients returns the workspaces connected right now. The TUI
	// connects them one by one after startup, so it is asked each time.
	clients func() []agentClient

	mu       sync.Mutex
	channels map[string]agent.Channel
	users    map[string]string
}

var _ agent.Backend = (*agentBackend)(nil)

func newAgentBackend(clients func() []agentClient) *agentBackend {
	return &agentBackend{
		clients:  clients,
		channels: make(map[string]agent.Channel),
		users:    make(map[string]string),
	}
}

func (b *agentBackend) Workspaces() []agent.Workspace {
	clients := b.clients()
	out := make([]agent.Workspace, 0, len(clients))
	for _, c := range clients {
		out = append(out, agent.Workspace{
			TeamID:   c.client.TeamID(),
			TeamName: c.teamName,
			UserID:   c.client.UserID(),
			UserName: c.client.UserName(),
		})
	}
	return out
}

func (b *agentBackend) client(teamID string) (*slackclient.Client, error) {
	for _, c := range b.clients() {
		if c.client.TeamID() == teamID {
			return c.client, nil
		}
	}
	return nil, errors.New("workspace " + teamID + " is not connected")
}

// agentConvType maps a Slack conversation to the agent's four types.
// buildChannelItem (channelitem.go) makes the same split for the
// sidebar, plus "app" for bot DMs, which needs the workspace's bot
// classification; the agent reports a bot DM as a dm and marks the
// message itself as a bot's.
func agentConvType(ch slack.Channel) agent.ConvType {
	switch {
	case ch.IsIM:
		return agent.ConvDM
	case ch.IsMpIM:
		return agent.ConvGroupDM
	case ch.IsPrivate:
		return agent.ConvPrivate
	default:
		return agent.ConvChannel
	}
}

func agentChannel(ch slack.Channel) agent.Channel {
	out := agent.Channel{ID: ch.ID, Name: ch.Name, Type: agentConvType(ch)}
	if ch.IsIM {
		out.UserID = ch.User
	}
	return out
}

func (b *agentBackend) Channel(ctx context.Context, teamID, channelID string) (agent.Channel, error) {
	key := teamID + "/" + channelID
	b.mu.Lock()
	ch, ok := b.channels[key]
	b.mu.Unlock()
	if ok {
		return ch, nil
	}
	client, err := b.client(teamID)
	if err != nil {
		return agent.Channel{}, err
	}
	info, err := client.GetConversationInfo(ctx, channelID)
	if err != nil {
		return agent.Channel{}, err
	}
	ch = agentChannel(*info)
	if ch.Type == agent.ConvDM && ch.UserID != "" {
		// A DM has no name of its own; show the other person's.
		if name, err := b.UserName(ctx, teamID, ch.UserID); err == nil {
			ch.Name = name
		}
	}
	b.mu.Lock()
	b.channels[key] = ch
	b.mu.Unlock()
	return ch, nil
}

func (b *agentBackend) Channels(ctx context.Context, teamID string) ([]agent.Channel, error) {
	client, err := b.client(teamID)
	if err != nil {
		return nil, err
	}
	list, err := client.GetChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]agent.Channel, 0, len(list))
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, raw := range list {
		ch := agentChannel(raw)
		if ch.Type == agent.ConvDM {
			// Names of DM peers already looked up are filled in; the
			// rest stay empty rather than costing one users.info each.
			ch.Name = b.users[teamID+"/"+ch.UserID]
		}
		if cached, ok := b.channels[teamID+"/"+ch.ID]; ok && ch.Name == "" {
			ch.Name = cached.Name
		}
		if ch.Type != agent.ConvDM || ch.Name != "" {
			b.channels[teamID+"/"+ch.ID] = ch
		}
		out = append(out, ch)
	}
	return out, nil
}

func (b *agentBackend) UserName(ctx context.Context, teamID, userID string) (string, error) {
	key := teamID + "/" + userID
	b.mu.Lock()
	name, ok := b.users[key]
	b.mu.Unlock()
	if ok {
		return name, nil
	}
	client, err := b.client(teamID)
	if err != nil {
		return "", err
	}
	profile, err := client.GetUserProfileContext(ctx, userID)
	if err != nil {
		return "", err
	}
	name = profileDisplayName(profile)
	b.mu.Lock()
	b.users[key] = name
	b.mu.Unlock()
	return name, nil
}

func agentFiles(files []slack.File) []agent.File {
	if len(files) == 0 {
		return nil
	}
	out := make([]agent.File, 0, len(files))
	for _, f := range files {
		out = append(out, agent.File{ID: f.ID, Name: f.Name, Mimetype: f.Mimetype, URL: f.URLPrivate})
	}
	return out
}

func (b *agentBackend) agentMessages(ctx context.Context, teamID string, msgs []slack.Message) []agent.Message {
	out := make([]agent.Message, 0, len(msgs))
	for _, m := range msgs {
		item := agent.Message{
			TS:         m.Timestamp,
			ThreadTS:   m.ThreadTimestamp,
			UserID:     m.User,
			UserName:   m.Username,
			BotID:      m.BotID,
			Text:       m.Text,
			Subtype:    m.SubType,
			ReplyCount: m.ReplyCount,
			Files:      agentFiles(m.Files),
		}
		if m.User != "" {
			// Best effort: a name that cannot be resolved leaves the
			// ID, which is still enough to act on.
			if name, err := b.UserName(ctx, teamID, m.User); err == nil && name != "" {
				item.UserName = name
			}
		}
		out = append(out, item)
	}
	return out
}

func (b *agentBackend) History(ctx context.Context, teamID, channelID, oldest string, limit int) ([]agent.Message, error) {
	client, err := b.client(teamID)
	if err != nil {
		return nil, err
	}
	msgs, err := client.GetHistory(ctx, channelID, limit, oldest)
	if err != nil {
		return nil, err
	}
	return b.agentMessages(ctx, teamID, msgs), nil
}

func (b *agentBackend) Replies(ctx context.Context, teamID, channelID, threadTS string) ([]agent.Message, error) {
	client, err := b.client(teamID)
	if err != nil {
		return nil, err
	}
	msgs, err := client.GetReplies(ctx, channelID, threadTS)
	if err != nil {
		return nil, err
	}
	return b.agentMessages(ctx, teamID, msgs), nil
}

func (b *agentBackend) Send(ctx context.Context, teamID, channelID, threadTS, text string) (string, error) {
	client, err := b.client(teamID)
	if err != nil {
		return "", err
	}
	if threadTS == "" {
		ts, _, err := client.SendMessage(ctx, channelID, text)
		return ts, err
	}
	ts, _, err := client.SendReply(ctx, channelID, threadTS, text, false)
	return ts, err
}

// SaveDraft creates the conversation's composer draft. drafts.create
// refuses with attached_draft_exists when the user already has one
// there, which is the behaviour agent.Backend asks for: the agent never
// overwrites something the user was typing.
func (b *agentBackend) SaveDraft(ctx context.Context, teamID, channelID, threadTS, text string) (string, error) {
	client, err := b.client(teamID)
	if err != nil {
		return "", err
	}
	d, err := client.CreateDraft(ctx, slackclient.DraftWrite{
		ChannelID: channelID,
		ThreadTS:  threadTS,
		Text:      text,
		Edited:    time.Now(),
	})
	if err != nil {
		return "", err
	}
	return d.ID, nil
}
