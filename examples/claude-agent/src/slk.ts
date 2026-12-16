// Client for slk's agent socket: JSON lines in both directions.
// Protocol: wiki/Agent-Mode.md in the slk repository.

import { EventEmitter } from "node:events";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";

export type Kind = "dm" | "group_dm" | "channel" | "mention" | "thread";

export interface Workspace {
  team_id: string;
  team_name: string;
  user_id: string;
  user_name?: string;
}

export interface Hello {
  type: "hello";
  protocol: number;
  mode: string;
  workspaces: Workspace[];
  send_enabled: boolean;
  drafts_enabled: boolean;
}

export interface MessageEvent {
  type: "message";
  team_id: string;
  channel_id: string;
  channel_name?: string;
  channel_type?: "dm" | "group_dm" | "channel" | "private";
  kinds?: Kind[];
  user_id?: string;
  user_name?: string;
  bot_id?: string;
  ts: string;
  thread_ts?: string;
  text?: string;
  subtype?: string;
  changed?: boolean;
  edited?: boolean;
  self?: boolean;
  can_reply?: boolean;
  rule?: string;
}

export interface OtherEvent {
  type: "message_deleted" | "reaction_added" | "reaction_removed" | "connected" | "disconnected" | "overflow";
  team_id?: string;
  channel_id?: string;
  ts?: string;
  dropped?: number;
}

export type SlkEvent = MessageEvent | OtherEvent;

/** A message as the history and replies commands return it. */
export interface HistoryMessage {
  ts: string;
  thread_ts?: string;
  user_id?: string;
  user_name?: string;
  bot_id?: string;
  text: string;
  subtype?: string;
}

/** A command slk refused. `code` is one of the protocol's error codes. */
export class SlkError extends Error {
  constructor(
    readonly code: string,
    message: string,
  ) {
    super(message || code);
    this.name = "SlkError";
  }
}

/** What the agent needs from slk. SlkClient implements it; tests fake it. */
export interface Slk {
  history(teamId: string, channelId: string, limit: number): Promise<HistoryMessage[]>;
  replies(teamId: string, channelId: string, threadTs: string): Promise<HistoryMessage[]>;
  draft(teamId: string, channelId: string, threadTs: string, text: string): Promise<void>;
  send(teamId: string, channelId: string, inReplyTo: string, text: string): Promise<void>;
}

export function defaultSocketPath(env: NodeJS.ProcessEnv = process.env): string {
  if (env.SLK_AGENT_SOCKET) return env.SLK_AGENT_SOCKET;
  const data = env.XDG_DATA_HOME || path.join(os.homedir(), ".local", "share");
  return path.join(data, "slk", "agent.sock");
}

interface Pending {
  resolve: (data: unknown) => void;
  reject: (err: Error) => void;
}

/**
 * One connection to the agent socket.
 *
 * Emits "event" (SlkEvent) for everything that is not the answer to a
 * command, and "close" once when the connection ends, after which every
 * outstanding and future request rejects.
 */
export class SlkClient extends EventEmitter implements Slk {
  private socket?: net.Socket;
  private nextId = 1;
  private pending = new Map<string, Pending>();
  private closed = false;

  constructor(private readonly socketPath: string) {
    super();
  }

  /** Connects, waits for hello and subscribes to events. */
  connect(): Promise<Hello> {
    return new Promise<Hello>((resolve, reject) => {
      const socket = net.createConnection(this.socketPath);
      this.socket = socket;
      let greeted = false;

      // A later error is followed by "close", which does the cleanup;
      // the listener stays on so it never becomes an uncaught exception.
      socket.on("error", (err) => {
        if (!greeted) reject(err);
      });
      socket.once("close", () => {
        this.closed = true;
        const gone = new Error("slk connection closed");
        for (const p of this.pending.values()) p.reject(gone);
        this.pending.clear();
        if (!greeted) reject(gone);
        this.emit("close");
      });

      const lines = readline.createInterface({ input: socket, crlfDelay: Infinity });
      lines.on("error", () => {}); // readline re-emits the socket's errors
      lines.on("line", (line) => {
        if (!line.trim()) return;
        let msg: Record<string, unknown>;
        try {
          msg = JSON.parse(line) as Record<string, unknown>;
        } catch {
          return; // not ours to interpret; slk only writes JSON
        }
        if (msg.type === "hello" && !greeted) {
          greeted = true;
          this.request("subscribe").then(
            () => resolve(msg as unknown as Hello),
            (err) => reject(err as Error),
          );
          return;
        }
        if (msg.type === "result") {
          this.settle(msg);
          return;
        }
        this.emit("event", msg as unknown as SlkEvent);
      });
    });
  }

  close(): void {
    this.socket?.destroy();
  }

  private settle(msg: Record<string, unknown>): void {
    const id = typeof msg.id === "string" ? msg.id : "";
    const p = this.pending.get(id);
    if (!p) return;
    this.pending.delete(id);
    if (msg.ok === true) {
      p.resolve(msg.data);
    } else {
      p.reject(new SlkError(String(msg.error ?? "unknown_error"), String(msg.message ?? "")));
    }
  }

  request<T = unknown>(cmd: string, args: Record<string, unknown> = {}): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      if (this.closed || !this.socket) {
        reject(new Error("slk connection closed"));
        return;
      }
      const id = String(this.nextId++);
      this.pending.set(id, { resolve: resolve as (data: unknown) => void, reject });
      this.socket.write(JSON.stringify({ id, cmd, ...args }) + "\n");
    });
  }

  async history(teamId: string, channelId: string, limit: number): Promise<HistoryMessage[]> {
    const data = await this.request<HistoryMessage[] | null>("history", {
      team_id: teamId,
      channel_id: channelId,
      limit,
    });
    return data ?? [];
  }

  async replies(teamId: string, channelId: string, threadTs: string): Promise<HistoryMessage[]> {
    const data = await this.request<HistoryMessage[] | null>("replies", {
      team_id: teamId,
      channel_id: channelId,
      thread_ts: threadTs,
    });
    return data ?? [];
  }

  async draft(teamId: string, channelId: string, threadTs: string, text: string): Promise<void> {
    await this.request("draft", { team_id: teamId, channel_id: channelId, thread_ts: threadTs, text });
  }

  async send(teamId: string, channelId: string, inReplyTo: string, text: string): Promise<void> {
    await this.request("send", { team_id: teamId, channel_id: channelId, in_reply_to: inReplyTo, text });
  }
}
