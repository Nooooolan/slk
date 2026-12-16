// The agent's decisions about which messages to act on and what to do
// with Claude's answer. No I/O of its own: slk and Claude are passed in,
// so the whole flow runs in tests without either.

import type { HistoryMessage, Kind, MessageEvent, Slk, SlkEvent, Workspace } from "./slk.js";
import { SlkError } from "./slk.js";

/**
 * dry-run: log what would be written, touch nothing.
 * draft:   save the reply as the conversation's composer draft.
 * send:    post the reply where slk's policy allows it, draft otherwise.
 */
export type Mode = "dry-run" | "draft" | "send";

export interface Decision {
  action: "reply" | "skip";
  text?: string;
  reason?: string;
}

export interface DecideInput {
  me: Workspace;
  event: MessageEvent;
  /** Oldest first. Includes the message to answer when slk returned it. */
  context: HistoryMessage[];
}

export type Decide = (input: DecideInput) => Promise<Decision>;

export interface AgentOptions {
  mode: Mode;
  /** A message is handled when it has at least one of these kinds. */
  kinds: Kind[];
  /** Quiet time to wait for in a conversation before answering. */
  debounceMs: number;
  /** How many earlier messages to show Claude. */
  contextMessages: number;
  log?: (line: string) => void;
}

/** Subtypes a person wrote; everything else is a system notice. */
const ANSWERABLE_SUBTYPES = new Set(["", "thread_broadcast", "file_share"]);

/**
 * Where a reply to ev belongs: its own thread if it is in one, a new
 * thread under it in a channel, the conversation itself in a DM. slk's
 * send command applies the same rule; drafts have to be told.
 */
export function replyThread(ev: MessageEvent): string {
  if (ev.thread_ts) return ev.thread_ts;
  if (ev.channel_type === "dm" || ev.channel_type === "group_dm") return "";
  return ev.ts;
}

export function shouldHandle(ev: MessageEvent, kinds: Kind[]): boolean {
  if (ev.self || ev.changed || ev.bot_id) return false;
  if (!ANSWERABLE_SUBTYPES.has(ev.subtype ?? "")) return false;
  if (!ev.text?.trim()) return false;
  return (ev.kinds ?? []).some((k) => kinds.includes(k));
}

interface Waiting {
  event: MessageEvent;
  timer: NodeJS.Timeout;
}

export class Agent {
  private readonly waiting = new Map<string, Waiting>();
  private readonly handled = new Set<string>();
  private queue: Promise<void> = Promise.resolve();
  private readonly log: (line: string) => void;

  constructor(
    private readonly slk: Slk,
    private readonly decide: Decide,
    private readonly workspaces: Workspace[],
    private readonly opts: AgentOptions,
  ) {
    this.log = opts.log ?? (() => {});
  }

  /** Feed every event from slk here. */
  onEvent(ev: SlkEvent): void {
    if (ev.type === "overflow") {
      this.log(`slk dropped ${ev.dropped ?? "some"} events; this agent is reading too slowly`);
      return;
    }
    if (ev.type !== "message") return;
    if (!shouldHandle(ev, this.opts.kinds)) return;
    const id = `${ev.team_id}/${ev.channel_id}/${ev.ts}`;
    if (this.handled.has(id)) return;
    this.handled.add(id);

    // People send a thought as several messages. Wait for a pause in
    // the conversation and answer the last one with the rest as context.
    const conversation = `${ev.team_id}/${ev.channel_id}/${ev.thread_ts ?? ""}`;
    const previous = this.waiting.get(conversation);
    if (previous) clearTimeout(previous.timer);
    const timer = setTimeout(() => {
      this.waiting.delete(conversation);
      this.queue = this.queue.then(() => this.answer(ev)).catch((err) => this.log(`error: ${String(err)}`));
    }, this.opts.debounceMs);
    this.waiting.set(conversation, { event: ev, timer });
  }

  /** Resolves once everything queued so far has been answered. */
  async idle(): Promise<void> {
    await this.queue;
  }

  /** Drops messages still waiting out their debounce. */
  stop(): void {
    for (const w of this.waiting.values()) clearTimeout(w.timer);
    this.waiting.clear();
  }

  private async answer(ev: MessageEvent): Promise<void> {
    const me = this.workspaces.find((w) => w.team_id === ev.team_id);
    if (!me) return;
    const where = `${ev.channel_type ?? "channel"} ${ev.channel_name ?? ev.channel_id}`;
    const from = ev.user_name ?? ev.user_id ?? "someone";

    const context = ev.thread_ts
      ? await this.slk.replies(ev.team_id, ev.channel_id, ev.thread_ts)
      : (await this.slk.history(ev.team_id, ev.channel_id, this.opts.contextMessages)).slice().reverse();

    const decision = await this.decide({ me, event: ev, context });
    const text = decision.text?.trim();
    if (decision.action !== "reply" || !text) {
      this.log(`skip  ${where} <- ${from}: ${decision.reason ?? "no reply needed"}`);
      return;
    }

    if (this.opts.mode === "dry-run") {
      this.log(`would reply  ${where} <- ${from}: ${text}`);
      return;
    }
    if (this.opts.mode === "send" && ev.can_reply) {
      try {
        await this.slk.send(ev.team_id, ev.channel_id, ev.ts, text);
        this.log(`sent  ${where} <- ${from} (rule ${ev.rule ?? "?"}): ${text}`);
        return;
      } catch (err) {
        // The policy can refuse between the event and now (rate limit,
        // someone else replied). Fall through and leave a draft.
        this.log(`send refused (${err instanceof SlkError ? err.code : String(err)}); saving a draft instead`);
      }
    }
    try {
      await this.slk.draft(ev.team_id, ev.channel_id, replyThread(ev), text);
      this.log(`draft ${where} <- ${from}: ${text}`);
    } catch (err) {
      if (err instanceof SlkError && err.code === "drafts_disabled") {
        this.log("drafts are off in slk: set [drafts] enabled = true in ~/.config/slk/agent.toml and restart slk");
      } else {
        // Most often: you already have a draft in that conversation,
        // and slk will not overwrite it.
        this.log(`could not save draft for ${where}: ${err instanceof Error ? err.message : String(err)}`);
      }
    }
  }
}
