// Package agent exposes a running slk to an external program (an LLM
// agent, a script) as a stream of JSON lines: Slack events go out, a
// small set of commands comes in.
//
// The package knows nothing about Slack's wire protocol or the TUI. It
// talks to the workspace through Backend, which cmd/slk implements over
// internal/slack, so both the headless mode (slk --agent) and the TUI
// serve the same protocol from the same code.
//
// Reading is always allowed. Writing is not: a send is accepted only as
// a reply to a message this process saw arrive and that the user's
// policy file allows (see Policy). With no policy file the endpoint is
// read-only.
package agent

// ProtocolVersion is sent in the hello line. Bump it on any change a
// client written against the previous version could misread.
const ProtocolVersion = 1

// Event types, the "type" field of every line slk writes.
const (
	TypeHello           = "hello"
	TypeResult          = "result"
	TypeMessage         = "message"
	TypeMessageDeleted  = "message_deleted"
	TypeReactionAdded   = "reaction_added"
	TypeReactionRemoved = "reaction_removed"
	TypeConnected       = "connected"
	TypeDisconnected    = "disconnected"
	TypeOverflow        = "overflow"
)

// Kind classifies an incoming message for the policy and for clients
// that filter. A message carries one conversation kind (dm, group_dm or
// channel) and any of the modifiers that apply.
type Kind string

const (
	KindDM      Kind = "dm"
	KindGroupDM Kind = "group_dm"
	KindChannel Kind = "channel"
	// KindMention: the text names the signed-in user directly. A
	// broadcast (@here, @channel, @everyone) is not a mention here:
	// answering one automatically is how an agent replies to a whole
	// channel by accident.
	KindMention Kind = "mention"
	// KindThread: a reply inside a thread, not the thread's root.
	KindThread Kind = "thread"
)

// ConvType is what kind of conversation a channel ID names.
type ConvType string

const (
	ConvDM      ConvType = "dm"
	ConvGroupDM ConvType = "group_dm"
	ConvChannel ConvType = "channel"
	ConvPrivate ConvType = "private"
)

// Workspace is one signed-in Slack workspace.
type Workspace struct {
	TeamID   string `json:"team_id"`
	TeamName string `json:"team_name"`
	UserID   string `json:"user_id"`
	UserName string `json:"user_name,omitempty"`
}

// Channel describes a conversation.
type Channel struct {
	ID   string   `json:"id"`
	Name string   `json:"name,omitempty"`
	Type ConvType `json:"type"`
	// UserID is the other party of a DM.
	UserID string `json:"user_id,omitempty"`
}

// File is an attachment's metadata. slk does not hand out file bytes.
type File struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Mimetype string `json:"mimetype,omitempty"`
	URL      string `json:"url,omitempty"`
}

// Message is one message as history and replies return it.
type Message struct {
	TS         string `json:"ts"`
	ThreadTS   string `json:"thread_ts,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	UserName   string `json:"user_name,omitempty"`
	BotID      string `json:"bot_id,omitempty"`
	Text       string `json:"text"`
	Subtype    string `json:"subtype,omitempty"`
	ReplyCount int    `json:"reply_count,omitempty"`
	Files      []File `json:"files,omitempty"`
}

// Hello is the first line on every connection.
type Hello struct {
	Type          string      `json:"type"`
	Protocol      int         `json:"protocol"`
	Mode          string      `json:"mode"`
	Workspaces    []Workspace `json:"workspaces"`
	SendEnabled   bool        `json:"send_enabled"`
	DraftsEnabled bool        `json:"drafts_enabled"`
}

// Event is a line slk writes when something happens in Slack. Fields
// that do not apply to the event's type are omitted.
type Event struct {
	Type        string `json:"type"`
	TeamID      string `json:"team_id,omitempty"`
	ChannelID   string `json:"channel_id,omitempty"`
	ChannelName string `json:"channel_name,omitempty"`
	ChannelType string `json:"channel_type,omitempty"`
	Kinds       []Kind `json:"kinds,omitempty"`
	UserID      string `json:"user_id,omitempty"`
	UserName    string `json:"user_name,omitempty"`
	BotID       string `json:"bot_id,omitempty"`
	TS          string `json:"ts,omitempty"`
	ThreadTS    string `json:"thread_ts,omitempty"`
	Text        string `json:"text,omitempty"`
	Subtype     string `json:"subtype,omitempty"`
	Files       []File `json:"files,omitempty"`
	Emoji       string `json:"emoji,omitempty"`
	// Changed: a re-delivery of a message already sent (an edit, an
	// unfurl). Never a reply trigger.
	Changed bool `json:"changed,omitempty"`
	Edited  bool `json:"edited,omitempty"`
	// Self: written by the signed-in user, which includes everything
	// the agent itself sent.
	Self bool `json:"self,omitempty"`
	// CanReply: a send naming this message as in_reply_to would pass
	// the policy right now. Rule names the rule that allows it.
	CanReply bool   `json:"can_reply,omitempty"`
	Rule     string `json:"rule,omitempty"`
	// Dropped is set on an overflow event: how many events this
	// connection missed because it was reading too slowly.
	Dropped int64 `json:"dropped,omitempty"`
}

// Command is a line a client writes. ID is echoed in the result so a
// client can match answers to requests; it may be empty.
type Command struct {
	ID        string `json:"id"`
	Cmd       string `json:"cmd"`
	TeamID    string `json:"team_id"`
	ChannelID string `json:"channel_id"`
	UserID    string `json:"user_id"`
	ThreadTS  string `json:"thread_ts"`
	Oldest    string `json:"oldest"`
	Limit     int    `json:"limit"`
	Text      string `json:"text"`
	InReplyTo string `json:"in_reply_to"`
}

// Result answers one Command.
type Result struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Cmd     string `json:"cmd,omitempty"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// Error codes a Result carries. Clients branch on these, so they are
// part of the protocol.
const (
	ErrBadJSON        = "bad_json"
	ErrUnknownCommand = "unknown_command"
	ErrBadArgument    = "bad_argument"
	ErrUnknownTeam    = "unknown_team"
	ErrBackend        = "backend_error"
	ErrSendDisabled   = "send_disabled"
	ErrDraftsDisabled = "drafts_disabled"
	ErrNoTrigger      = "in_reply_to_required"
	ErrUnknownTrigger = "unknown_trigger"
	ErrSelfMessage    = "self_message"
	ErrNotAllowed     = "not_allowed"
	ErrAlreadyReplied = "already_replied"
	ErrRateLimited    = "rate_limited"
)
