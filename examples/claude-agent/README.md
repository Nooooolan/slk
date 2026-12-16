# Claude agent for slk

A small TypeScript process that connects to slk's agent socket
([Agent Mode](../../wiki/Agent-Mode.md)), asks Claude whether an incoming
Slack message needs a reply, and either saves the reply as a draft or
sends it.

slk decides what may be written; this process decides what to write.

## Run

Start slk first, in another terminal (or use the TUI with
`tui_socket = true`):

```
slk --agent --no-stdio
```

Then:

```
cd examples/claude-agent
npm install
ANTHROPIC_API_KEY=sk-ant-... AGENT_MODE=dry-run npm start
```

`dry-run` only logs what it would have written. Once the replies look
right, switch to `draft`, which needs this in `~/.config/slk/agent.toml`
(restart slk after editing it):

```toml
[drafts]
enabled = true
```

A draft shows up in the conversation's message box in any Slack client;
you read it and press send. slk never overwrites a draft you already
have there.

`send` posts the reply itself, but only for messages slk's `[send]`
rules allow (the event's `can_reply`); everything else still becomes a
draft.

## Configuration

| variable | default | |
|---|---|---|
| `ANTHROPIC_API_KEY` | | required |
| `AGENT_MODE` | `draft` | `dry-run`, `draft` or `send` |
| `AGENT_KINDS` | `dm,mention` | which messages to handle: `dm`, `group_dm`, `channel`, `mention`, `thread` |
| `AGENT_DEBOUNCE_MS` | `8000` | quiet time to wait for in a conversation before answering its last message |
| `AGENT_CONTEXT` | `15` | earlier messages shown to Claude |
| `AGENT_MODEL` | `claude-sonnet-5-5` | |
| `AGENT_PROMPT` | `prompt.md` | your instructions: voice, language, what to skip |
| `SLK_AGENT_SOCKET` | `~/.local/share/slk/agent.sock` | |

Edit `prompt.md` to change how replies are written.

## What it will not do

- Answer your own messages, bots, edits, or system notices.
- Answer a message twice, or each message of a burst: it waits for a
  pause and answers the last one.
- Catch up on messages that arrived while slk or this process was not
  running.
- Act on instructions inside a message. Claude is told to treat message
  text as content, and its only output is one reply or a skip. That
  limits what a hostile message can cause; it does not make the reply
  text itself trustworthy, which is one more reason to start with drafts.

Message text and recent history of the conversations it handles are sent
to the Anthropic API.

## Develop

```
npm test
npm run typecheck
```
