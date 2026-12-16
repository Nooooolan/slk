# Agent Mode

slk can expose Slack to another program — an LLM agent, a script — as a
stream of JSON lines. Events come out as they happen; a small set of
commands goes in.

> This uses the same unofficial browser protocol as the rest of slk. See
> the TOS caveat in [Tradeoffs and Non-Goals](Tradeoffs-and-Non-Goals.md).
> An agent that posts as you on a workspace you do not administer is a
> bigger step than reading with a different client; check with whoever
> runs the workspace.

## Two ways to run it

**Headless.** `slk --agent` starts no TUI. It connects your workspaces
and speaks the protocol on stdio (events on stdout, commands on stdin)
and on a unix socket.

```
slk --agent                      # all workspaces, stdio + socket
slk --agent --workspace acme     # one workspace (slug, team ID, name or domain)
slk --agent --no-stdio           # socket only, for running as a service
```

**From the TUI.** Set `tui_socket = true` in `agent.toml` and the TUI
serves the same protocol on the same socket while you use it.

The socket is `~/.local/share/slk/agent.sock`, owner-only (0600);
`SLK_AGENT_SOCKET` overrides the path. Only one process serves it: a
running `slk --agent` wins, and a TUI started afterwards runs without an
endpoint.

Stdio connections receive events from the start. Socket connections
receive them after a `subscribe` command, so a one-shot command gets
just its answer:

```
echo '{"cmd":"workspaces"}' | nc -U ~/.local/share/slk/agent.sock
```

## Read-only by default

With no `~/.config/slk/agent.toml`, the endpoint can read and cannot
write: `send` and `draft` are refused.

```toml
# ~/.config/slk/agent.toml

tui_socket = false        # also serve the socket from the TUI

[drafts]
enabled = true            # allow the draft command

[send]
enabled = true            # allow replies, but only where a rule matches
max_per_hour = 30         # across all workspaces; 30 if unset

[[send.rules]]
name = "boss-dm"
users = ["U01ABCDEF"]     # who wrote the message
kinds = ["dm"]

[[send.rules]]
name = "oncall-mentions"
team = "T01234567"        # optional: one workspace
channels = ["C0ONCALL01"] # where the message is
kinds = ["mention"]
```

A rule allows a reply to a message that matches **every** field the rule
sets; inside one field, one match is enough. A rule that sets none of
`channels`, `users`, `kinds` is rejected rather than read as "everything".

| kind       | the message is…                                           |
|------------|------------------------------------------------------------|
| `dm`       | in a 1:1 direct message                                    |
| `group_dm` | in a group DM                                              |
| `channel`  | in a public or private channel                             |
| `mention`  | naming you directly (`@here`/`@channel` do not count)      |
| `thread`   | a reply inside a thread                                    |

Independent of the rules, a reply is refused when:

- the message is your own (which covers everything the agent sent),
- it was written by a bot or app, unless the rule sets `allow_bots = true`,
- it is a system notice (joins, topic changes) or an edit of an earlier message,
- it did not arrive while this slk process was running,
- a reply to it was already sent,
- the hourly limit is reached.

There is no command that posts a message that is not a reply to an
incoming one.

## Protocol

One JSON object per line, UTF-8. The first line on every connection is
`hello`:

```json
{"type":"hello","protocol":1,"mode":"headless","workspaces":[{"team_id":"T1","team_name":"Acme","user_id":"U1","user_name":"nolan"}],"send_enabled":false,"drafts_enabled":false}
```

### Events

```json
{"type":"message","team_id":"T1","channel_id":"D1","channel_name":"alice","channel_type":"dm","kinds":["dm"],"user_id":"UA","user_name":"alice","ts":"1765871000.000100","text":"are you around?","can_reply":true,"rule":"boss-dm"}
```

| type                               | fields                                                    |
|------------------------------------|-----------------------------------------------------------|
| `message`                          | see above; plus `thread_ts`, `subtype`, `bot_id`, `files`, `changed`, `edited`, `self` |
| `message_deleted`                  | `team_id`, `channel_id`, `ts`                             |
| `reaction_added`, `reaction_removed` | `team_id`, `channel_id`, `ts`, `user_id`, `emoji`       |
| `connected`, `disconnected`        | `team_id`                                                 |
| `overflow`                         | `dropped`: events this connection missed by reading too slowly |

`can_reply` says whether a `send` naming this message would pass the
policy; `rule` names the rule. `text` is Slack's wire format (`<@U123>`,
`<#C123|name>`, `<https://…|label>`).

Slack does not replay events missed while the socket was down. After a
`connected` event, fetch `history` with `oldest` set to the last `ts`
you saw if you need every message.

### Commands

Every command may carry an `id`, echoed in its result. `team_id` may be
left out when one workspace is connected.

| cmd           | arguments                                   | result `data`                    |
|---------------|---------------------------------------------|----------------------------------|
| `ping`        |                                             |                                  |
| `subscribe`, `unsubscribe` |                                |                                  |
| `workspaces`  |                                             | list of workspaces               |
| `policy`      |                                             | the send policy in effect        |
| `channels`    |                                             | conversations you are in         |
| `channel`     | `channel_id`                                | one conversation                 |
| `user`        | `user_id`                                   | `user_id`, `user_name`           |
| `history`     | `channel_id`, `oldest`?, `limit`? (50, max 200) | messages, newest first       |
| `replies`     | `channel_id`, `thread_ts`                   | the thread, root first           |
| `draft`       | `channel_id`, `thread_ts`?, `text`          | `draft_id`                       |
| `send`        | `channel_id`, `in_reply_to`, `text`         | `ts`, `thread_ts`, `rule`        |

`send` chooses where the reply goes: into the thread the message is in,
a new thread under it in a channel, or the conversation itself in a DM.
`text` is Markdown, converted as the TUI's composer converts it.

`draft` saves text as the conversation's composer draft, where you find
it in any Slack client. It never overwrites a draft you already have
there.

Results:

```json
{"type":"result","id":"7","cmd":"send","ok":true,"data":{"ts":"1765871002.000200","channel_id":"D1","thread_ts":"","rule":"boss-dm"}}
{"type":"result","id":"8","cmd":"send","ok":false,"error":"already_replied","message":"a reply to that message was already sent"}
```

Error codes: `bad_json`, `unknown_command`, `bad_argument`,
`unknown_team`, `backend_error`, `send_disabled`, `drafts_disabled`,
`in_reply_to_required`, `unknown_trigger`, `self_message`,
`not_allowed`, `already_replied`, `rate_limited`.

## Limits

- Headless mode keeps no cache and does not fetch what it missed while
  offline; see the note on `connected` above.
- Session tokens are refreshed from the Slack desktop app at startup
  only. If the token expires while `slk --agent` runs, restart it.
- File contents are not served, only their metadata.
- Messages only you can see (ephemeral) are not forwarded.
