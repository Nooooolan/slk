import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { test } from "node:test";

import { Agent, replyThread, shouldHandle, type AgentOptions, type Decide, type Decision } from "../src/agent.js";
import { buildPrompt } from "../src/decide.js";
import { SlkClient, SlkError, type HistoryMessage, type MessageEvent, type Slk, type Workspace } from "../src/slk.js";

const ME: Workspace = { team_id: "T1", team_name: "Acme", user_id: "UME", user_name: "nolan" };

function dm(over: Partial<MessageEvent> = {}): MessageEvent {
  return {
    type: "message",
    team_id: "T1",
    channel_id: "D1",
    channel_name: "alice",
    channel_type: "dm",
    kinds: ["dm"],
    user_id: "UA",
    user_name: "alice",
    ts: "100.1",
    text: "are you around?",
    ...over,
  };
}

class FakeSlk implements Slk {
  calls: string[] = [];
  sendError?: SlkError;
  draftError?: SlkError;
  historyResult: HistoryMessage[] = [
    { ts: "100.1", user_id: "UA", user_name: "alice", text: "are you around?" },
    { ts: "90.0", user_id: "UME", user_name: "nolan", text: "shipping it today" },
  ];
  async history(team: string, channel: string, limit: number) {
    this.calls.push(`history ${team} ${channel} ${limit}`);
    return this.historyResult;
  }
  async replies(team: string, channel: string, thread: string) {
    this.calls.push(`replies ${team} ${channel} ${thread}`);
    return [{ ts: thread, user_id: "UA", text: "root" }];
  }
  async draft(team: string, channel: string, thread: string, text: string) {
    this.calls.push(`draft ${team} ${channel} [${thread}] ${text}`);
    if (this.draftError) throw this.draftError;
  }
  async send(team: string, channel: string, inReplyTo: string, text: string) {
    this.calls.push(`send ${team} ${channel} ${inReplyTo} ${text}`);
    if (this.sendError) throw this.sendError;
  }
  writes() {
    return this.calls.filter((c) => c.startsWith("draft") || c.startsWith("send"));
  }
}

function setup(over: Partial<AgentOptions> = {}, decision: Decision = { action: "reply", text: "yes, here" }) {
  const slk = new FakeSlk();
  const seen: MessageEvent[] = [];
  const logs: string[] = [];
  const decide: Decide = async (input) => {
    seen.push(input.event);
    return decision;
  };
  const agent = new Agent(slk, decide, [ME], {
    mode: "draft",
    kinds: ["dm", "mention"],
    debounceMs: 15,
    contextMessages: 15,
    log: (l) => logs.push(l),
    ...over,
  });
  const settle = async () => {
    await new Promise((r) => setTimeout(r, 60));
    await agent.idle();
  };
  return { slk, agent, seen, logs, settle };
}

test("shouldHandle filters out what must never be answered", () => {
  const kinds = ["dm", "mention"] as const;
  assert.equal(shouldHandle(dm(), [...kinds]), true);
  assert.equal(shouldHandle(dm({ self: true }), [...kinds]), false, "own message");
  assert.equal(shouldHandle(dm({ changed: true }), [...kinds]), false, "edit or unfurl");
  assert.equal(shouldHandle(dm({ bot_id: "B1" }), [...kinds]), false, "bot");
  assert.equal(shouldHandle(dm({ subtype: "channel_join" }), [...kinds]), false, "system notice");
  assert.equal(shouldHandle(dm({ text: "  " }), [...kinds]), false, "empty text");
  assert.equal(shouldHandle(dm({ kinds: ["channel"], channel_type: "channel" }), [...kinds]), false, "plain channel message");
  assert.equal(shouldHandle(dm({ kinds: ["channel", "mention"], channel_type: "channel" }), [...kinds]), true, "mention");
});

test("replyThread places a reply where slk's send would", () => {
  assert.equal(replyThread(dm()), "");
  assert.equal(replyThread(dm({ channel_type: "group_dm" })), "");
  assert.equal(replyThread(dm({ channel_type: "channel", ts: "5.0" })), "5.0");
  assert.equal(replyThread(dm({ channel_type: "private", ts: "5.0", thread_ts: "3.0" })), "3.0");
});

test("draft mode saves a draft and never sends, even when slk would allow a send", async () => {
  const { slk, agent, settle } = setup();
  agent.onEvent(dm({ can_reply: true, rule: "boss-dm" }));
  await settle();
  assert.deepEqual(slk.writes(), ["draft T1 D1 [] yes, here"]);
  assert.deepEqual(slk.calls[0], "history T1 D1 15");
});

test("dry-run writes nothing", async () => {
  const { slk, agent, logs, settle } = setup({ mode: "dry-run" });
  agent.onEvent(dm({ can_reply: true }));
  await settle();
  assert.deepEqual(slk.writes(), []);
  assert.ok(logs.some((l) => l.startsWith("would reply")), logs.join("\n"));
});

test("send mode sends only when slk marked the message can_reply", async () => {
  const allowed = setup({ mode: "send" });
  allowed.agent.onEvent(dm({ can_reply: true, rule: "boss-dm" }));
  await allowed.settle();
  assert.deepEqual(allowed.slk.writes(), ["send T1 D1 100.1 yes, here"]);

  const notAllowed = setup({ mode: "send" });
  notAllowed.agent.onEvent(dm());
  await notAllowed.settle();
  assert.deepEqual(notAllowed.slk.writes(), ["draft T1 D1 [] yes, here"]);
});

test("a send slk refuses falls back to a draft", async () => {
  const { slk, agent, settle } = setup({ mode: "send" });
  slk.sendError = new SlkError("rate_limited", "the hourly reply limit is reached");
  agent.onEvent(dm({ can_reply: true }));
  await settle();
  assert.deepEqual(slk.writes(), ["send T1 D1 100.1 yes, here", "draft T1 D1 [] yes, here"]);
});

test("skip, or a reply with no text, writes nothing", async () => {
  for (const decision of [{ action: "skip", reason: "just thanks" }, { action: "reply", text: "  " }] as Decision[]) {
    const { slk, agent, settle } = setup({}, decision);
    agent.onEvent(dm());
    await settle();
    assert.deepEqual(slk.writes(), []);
  }
});

test("a burst in one conversation is answered once, for its last message", async () => {
  const { slk, agent, seen, settle } = setup();
  agent.onEvent(dm({ ts: "100.1", text: "hey" }));
  agent.onEvent(dm({ ts: "100.2", text: "quick question" }));
  agent.onEvent(dm({ ts: "100.3", text: "is the deploy done?" }));
  await settle();
  assert.deepEqual(seen.map((e) => e.ts), ["100.3"]);
  assert.equal(slk.writes().length, 1);
});

test("different conversations are answered separately, and a repeated event once", async () => {
  const { agent, seen, settle } = setup();
  agent.onEvent(dm({ ts: "1.0" }));
  agent.onEvent(dm({ ts: "1.0" })); // Slack repeats frames across reconnects
  agent.onEvent(dm({ ts: "2.0", channel_id: "D2", user_id: "UB" }));
  await settle();
  assert.deepEqual(seen.map((e) => `${e.channel_id}/${e.ts}`).sort(), ["D1/1.0", "D2/2.0"]);
});

test("a thread message reads the thread and drafts into it", async () => {
  const { slk, agent, settle } = setup();
  agent.onEvent(dm({ channel_id: "C1", channel_type: "channel", kinds: ["channel", "mention", "thread"], ts: "7.0", thread_ts: "5.0" }));
  await settle();
  assert.deepEqual(slk.calls, ["replies T1 C1 5.0", "draft T1 C1 [5.0] yes, here"]);
});

test("a draft slk refuses is logged, not thrown", async () => {
  const { slk, agent, logs, settle } = setup();
  slk.draftError = new SlkError("drafts_disabled", "drafts are off");
  agent.onEvent(dm());
  await settle();
  assert.ok(logs.some((l) => l.includes("[drafts] enabled = true")), logs.join("\n"));
});

test("the prompt shows history oldest first, labels the user's own lines, and marks the target once", () => {
  const prompt = buildPrompt({
    me: ME,
    event: dm(),
    context: [
      { ts: "90.0", user_id: "UME", user_name: "nolan", text: "shipping it today" },
      { ts: "100.1", user_id: "UA", user_name: "alice", text: "are you around?" },
    ],
  });
  assert.match(prompt, /<conversation>\n\[.*\] me: shipping it today\n<\/conversation>/);
  assert.match(prompt, /<message_to_answer>\n\[.*\] alice: are you around\?\n<\/message_to_answer>/);
  assert.equal(prompt.split("are you around?").length - 1, 1, "the target must not also appear in the history");
});

test("history from slk (newest first) reaches Claude oldest first", async () => {
  const slk = new FakeSlk();
  let context: HistoryMessage[] = [];
  const agent = new Agent(slk, async (input) => ((context = input.context), { action: "skip" }), [ME], {
    mode: "draft",
    kinds: ["dm"],
    debounceMs: 5,
    contextMessages: 15,
  });
  agent.onEvent(dm());
  await new Promise((r) => setTimeout(r, 40));
  await agent.idle();
  assert.deepEqual(context.map((m) => m.ts), ["90.0", "100.1"]);
});

// --- SlkClient against a socket speaking slk's protocol ---

async function fakeServer(t: { after: (fn: () => Promise<void>) => void }) {
  // A short directory: macOS limits unix socket paths to ~104 bytes.
  const dir = await mkdtemp(path.join(os.tmpdir(), "slka"));
  const socketPath = path.join(dir, "a.sock");
  const received: Record<string, unknown>[] = [];
  const sockets = new Set<net.Socket>();
  const server = net.createServer((socket) => {
    sockets.add(socket);
    socket.on("close", () => sockets.delete(socket));
    socket.on("error", () => {});
    const say = (obj: unknown) => socket.write(JSON.stringify(obj) + "\n");
    say({ type: "hello", protocol: 1, mode: "headless", workspaces: [ME], send_enabled: false, drafts_enabled: true });
    readline.createInterface({ input: socket }).on("line", (line) => {
      const cmd = JSON.parse(line) as Record<string, unknown>;
      received.push(cmd);
      if (cmd.cmd === "subscribe") {
        say({ type: "result", id: cmd.id, cmd: "subscribe", ok: true });
        say({ type: "message", team_id: "T1", channel_id: "D1", ts: "1.0", text: "hi", kinds: ["dm"] });
      } else if (cmd.cmd === "history") {
        say({ type: "result", id: cmd.id, cmd: "history", ok: true, data: [{ ts: "1.0", text: "hi" }] });
      } else if (cmd.cmd === "send") {
        say({ type: "result", id: cmd.id, cmd: "send", ok: false, error: "send_disabled", message: "read-only" });
      } else {
        say({ type: "result", id: cmd.id, cmd: cmd.cmd, ok: true });
      }
    });
  });
  await new Promise<void>((resolve) => server.listen(socketPath, resolve));
  t.after(async () => {
    for (const s of sockets) s.destroy();
    await new Promise<void>((resolve) => server.close(() => resolve()));
    await rm(dir, { recursive: true, force: true });
  });
  return { socketPath, received, dropAll: () => sockets.forEach((s) => s.destroy()) };
}

test("SlkClient: hello, subscribe, events, results and errors", async (t) => {
  const server = await fakeServer(t);
  const client = new SlkClient(server.socketPath);
  const events: unknown[] = [];
  client.on("event", (ev) => events.push(ev));

  const hello = await client.connect();
  assert.equal(hello.workspaces[0]?.user_id, "UME");
  assert.equal(server.received[0]?.cmd, "subscribe");

  const history = await client.history("T1", "D1", 3);
  assert.deepEqual(history, [{ ts: "1.0", text: "hi" }]);
  assert.deepEqual(
    { ...server.received[1], id: undefined },
    { id: undefined, cmd: "history", team_id: "T1", channel_id: "D1", limit: 3 },
  );
  assert.equal((events[0] as MessageEvent).text, "hi");

  await assert.rejects(client.send("T1", "D1", "1.0", "x"), (err: unknown) => {
    return err instanceof SlkError && err.code === "send_disabled";
  });
  await client.draft("T1", "D1", "", "wip");
  assert.equal(server.received.at(-1)?.text, "wip");

  const closed = new Promise<void>((resolve) => client.once("close", resolve));
  server.dropAll();
  await closed;
  await assert.rejects(client.history("T1", "D1", 1), /closed/);
});

test("SlkClient: connecting to a socket nobody serves rejects", async () => {
  const client = new SlkClient(path.join(os.tmpdir(), "slk-no-such-agent.sock"));
  await assert.rejects(client.connect());
});
