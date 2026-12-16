package main

import (
	"github.com/slack-go/slack"

	"github.com/gammons/slk/internal/agent"
	slackclient "github.com/gammons/slk/internal/slack"
)

// agentEventHandler is the WebSocket handler of the headless mode: it
// forwards messages, deletions, reactions and connection changes to the
// agent hub and ignores everything that only a UI would draw (typing,
// presence, read state, sections, stars).
//
// It keeps no state and writes no cache, so it has none of
// rtmEventHandler's ownership rules.
type agentEventHandler struct {
	teamID string
	hub    *agent.Hub
}

var _ slackclient.EventHandler = (*agentEventHandler)(nil)

func (h *agentEventHandler) OnMessage(channelID, userID, ts, text, threadTS, subtype string, changed, edited bool, files []slack.File, blocks slack.Blocks, attachments []slack.Attachment, botID, username string) {
	h.hub.Message(agent.Incoming{
		TeamID:    h.teamID,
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

func (h *agentEventHandler) OnMessageDeleted(channelID, ts string) {
	h.hub.MessageDeleted(h.teamID, channelID, ts)
}

func (h *agentEventHandler) OnReactionAdded(channelID, ts, userID, emoji string) {
	h.hub.Reaction(true, h.teamID, channelID, ts, userID, emoji)
}

func (h *agentEventHandler) OnReactionRemoved(channelID, ts, userID, emoji string) {
	h.hub.Reaction(false, h.teamID, channelID, ts, userID, emoji)
}

func (h *agentEventHandler) OnConnect()    { h.hub.Connection(h.teamID, true) }
func (h *agentEventHandler) OnDisconnect() { h.hub.Connection(h.teamID, false) }

// Ephemeral messages are visible to the user alone and never come back
// from history; an agent acting on one would act on something nobody
// else can see.
func (h *agentEventHandler) OnEphemeralMessage(slackclient.EphemeralMessage) {}

func (h *agentEventHandler) OnViewOpened(slackclient.View)                                 {}
func (h *agentEventHandler) OnViewUpdated(string, *slackclient.View)                       {}
func (h *agentEventHandler) OnPresenceChange(string, string)                               {}
func (h *agentEventHandler) OnUserTyping(string, string)                                   {}
func (h *agentEventHandler) OnAssistantStatus(slackclient.AssistantStatus)                 {}
func (h *agentEventHandler) OnSelfPresenceChange(string)                                   {}
func (h *agentEventHandler) OnDNDChange(bool, int64)                                       {}
func (h *agentEventHandler) OnBadgeCountsUpdated(int)                                      {}
func (h *agentEventHandler) OnChannelMarked(string, string, int, int)                      {}
func (h *agentEventHandler) OnThreadMarked(string, string, string, slackclient.Subscribed) {}
func (h *agentEventHandler) OnThreadSubscriptionChanged(string, string, string, bool)      {}
func (h *agentEventHandler) OnConversationOpened(slack.Channel)                            {}
func (h *agentEventHandler) OnChannelSectionUpserted(slackclient.ChannelSectionUpserted)   {}
func (h *agentEventHandler) OnChannelSectionDeleted(string)                                {}
func (h *agentEventHandler) OnChannelSectionChannelsUpserted(string, []string)             {}
func (h *agentEventHandler) OnChannelSectionChannelsRemoved(string, []string)              {}
func (h *agentEventHandler) OnPrefChange(string, string)                                   {}
func (h *agentEventHandler) OnMemberJoined(string, string)                                 {}
func (h *agentEventHandler) OnMemberLeft(string, string)                                   {}
func (h *agentEventHandler) OnUserStatusChange(string, slackclient.UserStatus)             {}
func (h *agentEventHandler) OnUserInvalidated(string)                                      {}
func (h *agentEventHandler) OnDNDInvalidated(string)                                       {}
func (h *agentEventHandler) OnUserDNDChange(string, bool, int64)                           {}
func (h *agentEventHandler) OnEmojiChanged(string, string, []string, string)               {}
func (h *agentEventHandler) OnStarChanged(slackclient.StarChange, bool)                    {}
