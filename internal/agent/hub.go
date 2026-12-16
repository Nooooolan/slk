package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Backend is the workspace as the agent endpoint needs it. cmd/slk
// implements it over internal/slack. Implementations must be safe for
// concurrent use and should cache Channel and UserName: the hub calls
// both for every incoming message.
type Backend interface {
	Workspaces() []Workspace
	Channel(ctx context.Context, teamID, channelID string) (Channel, error)
	Channels(ctx context.Context, teamID string) ([]Channel, error)
	UserName(ctx context.Context, teamID, userID string) (string, error)
	// History returns up to limit messages newer than oldest ("" for
	// the latest), newest first, as Slack returns them.
	History(ctx context.Context, teamID, channelID, oldest string, limit int) ([]Message, error)
	// Replies returns a thread, root first.
	Replies(ctx context.Context, teamID, channelID, threadTS string) ([]Message, error)
	// Send posts text and returns the new message's timestamp.
	// threadTS "" posts to the conversation itself.
	Send(ctx context.Context, teamID, channelID, threadTS, text string) (string, error)
	// SaveDraft stores text as the conversation's composer draft and
	// returns the draft's ID. It must not overwrite a draft the user
	// already has there.
	SaveDraft(ctx context.Context, teamID, channelID, threadTS, text string) (string, error)
}

// Incoming is a message event as the WebSocket handler hands it over.
type Incoming struct {
	TeamID    string
	ChannelID string
	UserID    string
	BotID     string
	// Username is the display name a bot message carries in place of
	// a user ID.
	Username string
	TS       string
	ThreadTS string
	Text     string
	Subtype  string
	Changed  bool
	Edited   bool
	Files    []File
}

const (
	// queueSize bounds events waiting for enrichment. The WebSocket
	// dispatcher must never block on an agent, so a full queue drops.
	queueSize = 1024
	// triggerCap bounds the messages remembered as possible reply
	// targets. Oldest are forgotten first.
	triggerCap = 5000
	// enrichTimeout bounds the channel and user lookups for one event.
	enrichTimeout = 10 * time.Second
	// commandTimeout bounds one command's backend call.
	commandTimeout = 30 * time.Second
)

type triggerKey struct{ team, channel, ts string }

type trigger struct {
	threadTS string
	conv     ConvType
	subject  Subject
	system   bool
	replied  bool
}

// Hub fans Slack events out to connected clients and executes their
// commands under the policy.
type Hub struct {
	mode    string
	cfg     Config
	backend Backend
	now     func() time.Time

	queue        chan func(context.Context)
	queueDropped atomic.Int64

	mu       sync.Mutex
	conns    map[*conn]struct{}
	triggers map[triggerKey]*trigger
	order    []triggerKey
	sent     []time.Time
}

// NewHub returns a hub in the given mode ("headless" or "tui", reported
// in hello). cfg must already be validated. Run must be started for
// events to flow.
func NewHub(mode string, cfg Config, backend Backend) *Hub {
	return &Hub{
		mode:     mode,
		cfg:      cfg,
		backend:  backend,
		now:      time.Now,
		queue:    make(chan func(context.Context), queueSize),
		conns:    make(map[*conn]struct{}),
		triggers: make(map[triggerKey]*trigger),
	}
}

// Run processes queued events in arrival order until ctx is done.
func (h *Hub) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case fn := <-h.queue:
			if n := h.queueDropped.Swap(0); n > 0 {
				h.broadcast(Event{Type: TypeOverflow, Dropped: n})
			}
			fn(ctx)
		}
	}
}

func (h *Hub) enqueue(fn func(context.Context)) {
	select {
	case h.queue <- fn:
	default:
		h.queueDropped.Add(1)
	}
}

// Message queues an incoming message. It never blocks.
func (h *Hub) Message(in Incoming) {
	h.enqueue(func(ctx context.Context) { h.processMessage(ctx, in) })
}

// MessageDeleted queues a deletion. It never blocks.
func (h *Hub) MessageDeleted(teamID, channelID, ts string) {
	h.enqueue(func(context.Context) {
		h.mu.Lock()
		delete(h.triggers, triggerKey{teamID, channelID, ts})
		h.mu.Unlock()
		h.broadcast(Event{Type: TypeMessageDeleted, TeamID: teamID, ChannelID: channelID, TS: ts})
	})
}

// Reaction queues a reaction change. It never blocks.
func (h *Hub) Reaction(added bool, teamID, channelID, ts, userID, emoji string) {
	typ := TypeReactionRemoved
	if added {
		typ = TypeReactionAdded
	}
	h.enqueue(func(context.Context) {
		h.broadcast(Event{Type: typ, TeamID: teamID, ChannelID: channelID, TS: ts, UserID: userID, Emoji: emoji})
	})
}

// Connection queues a WebSocket connect or disconnect. After a
// disconnect, events may have been missed: Slack does not replay them,
// so a client that needs every message should fetch history from its
// last seen timestamp when it sees the next connected event.
func (h *Hub) Connection(teamID string, connected bool) {
	typ := TypeDisconnected
	if connected {
		typ = TypeConnected
	}
	h.enqueue(func(context.Context) { h.broadcast(Event{Type: typ, TeamID: teamID}) })
}

func (h *Hub) workspace(teamID string) (Workspace, bool) {
	all := h.backend.Workspaces()
	if teamID == "" {
		if len(all) == 1 {
			return all[0], true
		}
		return Workspace{}, false
	}
	for _, w := range all {
		if w.TeamID == teamID {
			return w, true
		}
	}
	return Workspace{}, false
}

// convFromID guesses a conversation's type from its ID when the lookup
// failed. Only the D prefix is reliable; everything else is treated as
// a channel, the kind with the strictest reply placement.
func convFromID(channelID string) ConvType {
	if strings.HasPrefix(channelID, "D") {
		return ConvDM
	}
	return ConvChannel
}

// replySubtype reports whether a message with this subtype is something
// a person said, as opposed to a system notice (channel_join,
// channel_topic, …) that nobody expects an answer to.
func replySubtype(subtype string) bool {
	switch subtype {
	case "", "thread_broadcast", "file_share", "me_message", "bot_message":
		return true
	}
	return false
}

func (h *Hub) processMessage(ctx context.Context, in Incoming) {
	ctx, cancel := context.WithTimeout(ctx, enrichTimeout)
	defer cancel()

	ws, _ := h.workspace(in.TeamID)
	ch, err := h.backend.Channel(ctx, in.TeamID, in.ChannelID)
	if err != nil || ch.Type == "" {
		ch = Channel{ID: in.ChannelID, Type: convFromID(in.ChannelID)}
	}
	userName := in.Username
	if in.UserID != "" {
		if name, err := h.backend.UserName(ctx, in.TeamID, in.UserID); err == nil && name != "" {
			userName = name
		}
	}

	subject := Subject{
		TeamID:    in.TeamID,
		ChannelID: in.ChannelID,
		UserID:    in.UserID,
		Kinds:     Classify(ch.Type, in.TS, in.ThreadTS, in.Text, ws.UserID),
		Self:      in.UserID != "" && in.UserID == ws.UserID,
		Bot:       in.BotID != "" || in.Subtype == "bot_message",
		Changed:   in.Changed,
	}
	system := !replySubtype(in.Subtype)
	rule, allowed := h.cfg.Allow(subject)
	if system {
		rule, allowed = "", false
	}

	if !in.Changed {
		h.remember(triggerKey{in.TeamID, in.ChannelID, in.TS}, &trigger{
			threadTS: in.ThreadTS,
			conv:     ch.Type,
			subject:  subject,
			system:   system,
		})
	}

	h.broadcast(Event{
		Type:        TypeMessage,
		TeamID:      in.TeamID,
		ChannelID:   in.ChannelID,
		ChannelName: ch.Name,
		ChannelType: string(ch.Type),
		Kinds:       subject.Kinds,
		UserID:      in.UserID,
		UserName:    userName,
		BotID:       in.BotID,
		TS:          in.TS,
		ThreadTS:    in.ThreadTS,
		Text:        in.Text,
		Subtype:     in.Subtype,
		Files:       in.Files,
		Changed:     in.Changed,
		Edited:      in.Edited,
		Self:        subject.Self,
		CanReply:    allowed,
		Rule:        rule,
	})
}

func (h *Hub) remember(k triggerKey, t *trigger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.triggers[k]; ok {
		// A second delivery of the same message (Slack does repeat
		// frames across reconnects) must not reset replied.
		return
	}
	h.triggers[k] = t
	h.order = append(h.order, k)
	for len(h.order) > triggerCap {
		delete(h.triggers, h.order[0])
		h.order = h.order[1:]
	}
}

func (h *Hub) broadcast(ev Event) {
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	h.mu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		if c.subscribed.Load() {
			c.offer(line)
		}
	}
}

func (h *Hub) hello() Hello {
	return Hello{
		Type:          TypeHello,
		Protocol:      ProtocolVersion,
		Mode:          h.mode,
		Workspaces:    h.backend.Workspaces(),
		SendEnabled:   h.cfg.Send.Enabled,
		DraftsEnabled: h.cfg.Drafts.Enabled,
	}
}

func fail(cmd Command, code, msg string) Result {
	return Result{Type: TypeResult, ID: cmd.ID, Cmd: cmd.Cmd, Error: code, Message: msg}
}

func done(cmd Command, data any) Result {
	return Result{Type: TypeResult, ID: cmd.ID, Cmd: cmd.Cmd, OK: true, Data: data}
}

// execute runs one command for c.
func (h *Hub) execute(ctx context.Context, c *conn, cmd Command) Result {
	switch cmd.Cmd {
	case "ping":
		return done(cmd, nil)
	case "subscribe":
		c.subscribed.Store(true)
		return done(cmd, nil)
	case "unsubscribe":
		c.subscribed.Store(false)
		return done(cmd, nil)
	case "workspaces":
		return done(cmd, h.backend.Workspaces())
	case "policy":
		return done(cmd, map[string]any{
			"send_enabled":   h.cfg.Send.Enabled,
			"drafts_enabled": h.cfg.Drafts.Enabled,
			"max_per_hour":   h.cfg.maxPerHour(),
			"rules":          h.cfg.Send.Rules,
		})
	case "channels", "channel", "user", "history", "replies", "draft", "send":
	default:
		return fail(cmd, ErrUnknownCommand, "unknown cmd "+cmd.Cmd)
	}

	ws, ok := h.workspace(cmd.TeamID)
	if !ok {
		if cmd.TeamID == "" {
			return fail(cmd, ErrUnknownTeam, "team_id is required when more than one workspace is signed in")
		}
		return fail(cmd, ErrUnknownTeam, "no workspace "+cmd.TeamID)
	}
	team := ws.TeamID
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	need := func(name, v string) *Result {
		if strings.TrimSpace(v) == "" {
			r := fail(cmd, ErrBadArgument, name+" is required")
			return &r
		}
		return nil
	}

	switch cmd.Cmd {
	case "channels":
		list, err := h.backend.Channels(ctx, team)
		if err != nil {
			return fail(cmd, ErrBackend, err.Error())
		}
		return done(cmd, list)
	case "channel":
		if r := need("channel_id", cmd.ChannelID); r != nil {
			return *r
		}
		ch, err := h.backend.Channel(ctx, team, cmd.ChannelID)
		if err != nil {
			return fail(cmd, ErrBackend, err.Error())
		}
		return done(cmd, ch)
	case "user":
		if r := need("user_id", cmd.UserID); r != nil {
			return *r
		}
		name, err := h.backend.UserName(ctx, team, cmd.UserID)
		if err != nil {
			return fail(cmd, ErrBackend, err.Error())
		}
		return done(cmd, map[string]string{"user_id": cmd.UserID, "user_name": name})
	case "history":
		if r := need("channel_id", cmd.ChannelID); r != nil {
			return *r
		}
		limit := cmd.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 200 {
			limit = 200
		}
		msgs, err := h.backend.History(ctx, team, cmd.ChannelID, cmd.Oldest, limit)
		if err != nil {
			return fail(cmd, ErrBackend, err.Error())
		}
		return done(cmd, msgs)
	case "replies":
		if r := need("channel_id", cmd.ChannelID); r != nil {
			return *r
		}
		if r := need("thread_ts", cmd.ThreadTS); r != nil {
			return *r
		}
		msgs, err := h.backend.Replies(ctx, team, cmd.ChannelID, cmd.ThreadTS)
		if err != nil {
			return fail(cmd, ErrBackend, err.Error())
		}
		return done(cmd, msgs)
	case "draft":
		return h.draft(ctx, team, cmd)
	default: // "send"
		return h.send(ctx, team, cmd)
	}
}

func checkText(cmd Command) *Result {
	if strings.TrimSpace(cmd.Text) == "" {
		r := fail(cmd, ErrBadArgument, "text is required")
		return &r
	}
	if len([]rune(cmd.Text)) > MaxTextLen {
		r := fail(cmd, ErrBadArgument, "text is longer than the limit")
		return &r
	}
	return nil
}

func (h *Hub) draft(ctx context.Context, team string, cmd Command) Result {
	if !h.cfg.Drafts.Enabled {
		return fail(cmd, ErrDraftsDisabled, "drafts are off; set [drafts] enabled = true in agent.toml")
	}
	if strings.TrimSpace(cmd.ChannelID) == "" {
		return fail(cmd, ErrBadArgument, "channel_id is required")
	}
	if r := checkText(cmd); r != nil {
		return *r
	}
	id, err := h.backend.SaveDraft(ctx, team, cmd.ChannelID, cmd.ThreadTS, cmd.Text)
	if err != nil {
		return fail(cmd, ErrBackend, err.Error())
	}
	return done(cmd, map[string]string{"draft_id": id, "channel_id": cmd.ChannelID, "thread_ts": cmd.ThreadTS})
}

// send posts a reply to the message named by in_reply_to, if the policy
// allows one. Every refusal is decided before anything reaches Slack.
func (h *Hub) send(ctx context.Context, team string, cmd Command) Result {
	if !h.cfg.Send.Enabled {
		return fail(cmd, ErrSendDisabled, "sending is off; this endpoint is read-only")
	}
	if strings.TrimSpace(cmd.InReplyTo) == "" {
		return fail(cmd, ErrNoTrigger, "in_reply_to (the ts of the message being answered) is required")
	}
	if strings.TrimSpace(cmd.ChannelID) == "" {
		return fail(cmd, ErrBadArgument, "channel_id is required")
	}
	if r := checkText(cmd); r != nil {
		return *r
	}

	key := triggerKey{team, cmd.ChannelID, cmd.InReplyTo}
	now := h.now()

	h.mu.Lock()
	t, ok := h.triggers[key]
	switch {
	case !ok:
		h.mu.Unlock()
		return fail(cmd, ErrUnknownTrigger, "no message with that ts arrived in this channel while slk was running")
	case t.subject.Self:
		h.mu.Unlock()
		return fail(cmd, ErrSelfMessage, "that message is your own")
	case t.system:
		h.mu.Unlock()
		return fail(cmd, ErrNotAllowed, "that message is a system notice")
	}
	rule, allowed := h.cfg.Allow(t.subject)
	if !allowed {
		h.mu.Unlock()
		return fail(cmd, ErrNotAllowed, "no send rule allows a reply to that message")
	}
	if t.replied {
		h.mu.Unlock()
		return fail(cmd, ErrAlreadyReplied, "a reply to that message was already sent")
	}
	cutoff := now.Add(-time.Hour)
	kept := h.sent[:0]
	for _, at := range h.sent {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	h.sent = kept
	if len(h.sent) >= h.cfg.maxPerHour() {
		h.mu.Unlock()
		return fail(cmd, ErrRateLimited, "the hourly reply limit is reached")
	}
	// Reserve before the network call, so two clients answering the
	// same message cannot both get through.
	t.replied = true
	h.sent = append(h.sent, now)
	threadTS := ReplyThread(t.conv, cmd.InReplyTo, t.threadTS)
	h.mu.Unlock()

	ts, err := h.backend.Send(ctx, team, cmd.ChannelID, threadTS, cmd.Text)
	if err != nil {
		h.mu.Lock()
		t.replied = false
		for i := len(h.sent) - 1; i >= 0; i-- {
			if h.sent[i].Equal(now) {
				h.sent = append(h.sent[:i], h.sent[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
		return fail(cmd, ErrBackend, err.Error())
	}
	return done(cmd, map[string]string{
		"ts":         ts,
		"channel_id": cmd.ChannelID,
		"thread_ts":  threadTS,
		"rule":       rule,
	})
}
