package agent

import (
	"fmt"
	"strings"
)

// DefaultMaxPerHour caps automatic replies when the policy sets no cap.
const DefaultMaxPerHour = 30

// MaxTextLen bounds one outgoing message. Slack truncates near 40,000
// characters; an agent that wants to post more than this is more likely
// looping than writing.
const MaxTextLen = 4000

// Config is the agent policy file (agent.toml). The zero value is the
// default and is read-only: no sends, no drafts, no socket in the TUI.
//
// The toml tags are read by cmd/slk, which owns the TOML dependency;
// this package stays stdlib-only.
type Config struct {
	// TUISocket makes the TUI listen on the agent socket too. Off by
	// default: a TUI user who never asked for an agent endpoint should
	// not get one.
	TUISocket bool        `toml:"tui_socket"`
	Send      SendConfig  `toml:"send"`
	Drafts    DraftConfig `toml:"drafts"`
}

// DraftConfig controls the draft command, which saves text to the
// conversation's composer draft without sending it.
type DraftConfig struct {
	Enabled bool `toml:"enabled"`
}

// SendConfig controls automatic replies.
type SendConfig struct {
	Enabled bool `toml:"enabled"`
	// MaxPerHour caps replies across all workspaces in any rolling
	// hour. 0 means DefaultMaxPerHour.
	MaxPerHour int    `toml:"max_per_hour"`
	Rules      []Rule `toml:"rules"`
}

// Rule allows replies to incoming messages that match every field it
// sets. An empty field does not constrain. Within a field, one match is
// enough.
type Rule struct {
	Name string `toml:"name"`
	// Team limits the rule to one workspace (team ID).
	Team string `toml:"team"`
	// Channels are conversation IDs (C…, G…, D…) the message is in.
	Channels []string `toml:"channels"`
	// Users are the user IDs of the message's author.
	Users []string `toml:"users"`
	// Kinds are message kinds: dm, group_dm, channel, mention, thread.
	Kinds []string `toml:"kinds"`
	// AllowBots lets the rule match messages written by apps and bots.
	// Off by default: two automations answering each other is the loop
	// this policy exists to prevent.
	AllowBots bool `toml:"allow_bots"`
}

var validKinds = map[Kind]bool{
	KindDM: true, KindGroupDM: true, KindChannel: true, KindMention: true, KindThread: true,
}

// Validate reports the first problem that would make the policy mean
// something other than what was written. A rule that constrains nothing
// is an error, not "allow everything": an empty table in a config file
// is far more often a mistake than a decision.
func (c Config) Validate() error {
	if c.Send.MaxPerHour < 0 {
		return fmt.Errorf("send.max_per_hour must not be negative")
	}
	for i, r := range c.Send.Rules {
		label := r.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if len(r.Channels) == 0 && len(r.Users) == 0 && len(r.Kinds) == 0 {
			return fmt.Errorf("send rule %s sets none of channels, users, kinds; it would match every message", label)
		}
		for _, k := range r.Kinds {
			if !validKinds[Kind(k)] {
				return fmt.Errorf("send rule %s: unknown kind %q (want dm, group_dm, channel, mention or thread)", label, k)
			}
		}
		for _, id := range append(append([]string{}, r.Channels...), r.Users...) {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("send rule %s: empty ID in channels or users", label)
			}
		}
	}
	return nil
}

func (c Config) maxPerHour() int {
	if c.Send.MaxPerHour > 0 {
		return c.Send.MaxPerHour
	}
	return DefaultMaxPerHour
}

// Subject is what the policy looks at: one incoming message.
type Subject struct {
	TeamID    string
	ChannelID string
	UserID    string
	Kinds     []Kind
	Self      bool
	Bot       bool
	Changed   bool
}

// Allow reports whether a reply to s is permitted, and by which rule.
// The returned name is the rule's Name, or "#n" for an unnamed rule.
func (c Config) Allow(s Subject) (string, bool) {
	if !c.Send.Enabled || s.Self || s.Changed {
		return "", false
	}
	for i, r := range c.Send.Rules {
		if r.matches(s) {
			if r.Name != "" {
				return r.Name, true
			}
			return fmt.Sprintf("#%d", i+1), true
		}
	}
	return "", false
}

func (r Rule) matches(s Subject) bool {
	if s.Bot && !r.AllowBots {
		return false
	}
	if r.Team != "" && r.Team != s.TeamID {
		return false
	}
	if len(r.Channels) > 0 && !contains(r.Channels, s.ChannelID) {
		return false
	}
	if len(r.Users) > 0 && !contains(r.Users, s.UserID) {
		return false
	}
	if len(r.Kinds) > 0 {
		hit := false
		for _, k := range s.Kinds {
			if contains(r.Kinds, string(k)) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Classify returns the kinds of a message in a conversation of type
// conv. selfID is the signed-in user.
func Classify(conv ConvType, ts, threadTS, text, selfID string) []Kind {
	var kinds []Kind
	switch conv {
	case ConvDM:
		kinds = append(kinds, KindDM)
	case ConvGroupDM:
		kinds = append(kinds, KindGroupDM)
	default:
		kinds = append(kinds, KindChannel)
	}
	if mentionsDirectly(text, selfID) {
		kinds = append(kinds, KindMention)
	}
	if threadTS != "" && threadTS != ts {
		kinds = append(kinds, KindThread)
	}
	return kinds
}

// mentionsDirectly is narrower than internal/mention.InText on purpose:
// that one also counts <!here>, <!channel> and <!everyone>, which is
// right for a notification badge and wrong for deciding whether an
// agent may answer.
func mentionsDirectly(text, selfID string) bool {
	if selfID == "" {
		return false
	}
	return strings.Contains(text, "<@"+selfID+">") || strings.Contains(text, "<@"+selfID+"|")
}

// ReplyThread returns the thread a reply to the given message belongs
// in: the message's own thread if it is in one, a new thread under the
// message in a channel, and the conversation itself ("") in a DM.
func ReplyThread(conv ConvType, ts, threadTS string) string {
	if threadTS != "" {
		return threadTS
	}
	if conv == ConvDM || conv == ConvGroupDM {
		return ""
	}
	return ts
}
