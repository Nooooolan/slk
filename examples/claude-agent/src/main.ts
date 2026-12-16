// Entry point: connect to slk's agent socket and answer messages with Claude.
//
//   ANTHROPIC_API_KEY=... npm start
//
// Configuration is by environment variable; see README.md.

import { readFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { Agent, type Mode } from "./agent.js";
import { claudeDecide } from "./decide.js";
import { SlkClient, defaultSocketPath, type Kind, type SlkEvent } from "./slk.js";

const KINDS: Kind[] = ["dm", "group_dm", "channel", "mention", "thread"];
const MODES: Mode[] = ["dry-run", "draft", "send"];

function log(line: string): void {
  process.stderr.write(`${new Date().toISOString().slice(11, 19)} ${line}\n`);
}

function fail(message: string): never {
  process.stderr.write(`${message}\n`);
  process.exit(1);
}

function readConfig(env: NodeJS.ProcessEnv) {
  const mode = (env.AGENT_MODE ?? "draft") as Mode;
  if (!MODES.includes(mode)) fail(`AGENT_MODE must be one of ${MODES.join(", ")}`);

  const kinds = (env.AGENT_KINDS ?? "dm,mention")
    .split(",")
    .map((k) => k.trim())
    .filter(Boolean) as Kind[];
  const unknown = kinds.filter((k) => !KINDS.includes(k));
  if (unknown.length || kinds.length === 0) fail(`AGENT_KINDS must list some of ${KINDS.join(", ")}`);

  const number = (name: string, fallback: number): number => {
    const raw = env[name];
    if (raw === undefined || raw === "") return fallback;
    const n = Number(raw);
    if (!Number.isFinite(n) || n < 0) fail(`${name} must be a non-negative number`);
    return n;
  };

  const here = path.dirname(fileURLToPath(import.meta.url));
  return {
    mode,
    kinds,
    debounceMs: number("AGENT_DEBOUNCE_MS", 8000),
    contextMessages: Math.max(1, Math.min(200, number("AGENT_CONTEXT", 15))),
    model: env.AGENT_MODEL ?? "claude-sonnet-5-5",
    promptPath: env.AGENT_PROMPT ?? path.join(here, "..", "prompt.md"),
    socketPath: defaultSocketPath(env),
  };
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

async function main(): Promise<void> {
  const config = readConfig(process.env);
  if (!process.env.ANTHROPIC_API_KEY) fail("ANTHROPIC_API_KEY is not set");

  let instructions = "";
  try {
    instructions = (await readFile(config.promptPath, "utf8")).replace(/<!--[\s\S]*?-->/g, "");
  } catch {
    log(`no instructions file at ${config.promptPath}; using the built-in frame only`);
  }
  const decide = claudeDecide({ model: config.model, instructions });

  let stopping = false;
  let current: SlkClient | undefined;
  for (const signal of ["SIGINT", "SIGTERM"] as const) {
    process.once(signal, () => {
      stopping = true;
      current?.close();
    });
  }

  let wait = 1000;
  while (!stopping) {
    const slk = new SlkClient(config.socketPath);
    current = slk;
    try {
      const hello = await slk.connect();
      wait = 1000;
      log(
        `connected to slk (${hello.mode}): ${hello.workspaces.map((w) => w.team_name).join(", ")}; ` +
          `mode ${config.mode}, kinds ${config.kinds.join("+")}, model ${config.model}`,
      );
      if (config.mode === "send" && !hello.send_enabled) {
        log("slk has sending off, so every reply will be saved as a draft");
      }
      if (config.mode !== "dry-run" && !hello.drafts_enabled) {
        log("slk has drafts off: set [drafts] enabled = true in ~/.config/slk/agent.toml and restart slk");
      }

      const agent = new Agent(slk, decide, hello.workspaces, { ...config, log });
      slk.on("event", (ev: SlkEvent) => {
        if (ev.type === "disconnected") log("slk lost its Slack connection; messages sent meanwhile are not replayed");
        agent.onEvent(ev);
      });
      await new Promise<void>((resolve) => slk.once("close", resolve));
      agent.stop();
      if (!stopping) log("slk connection closed");
    } catch (err) {
      if (!stopping) log(`cannot reach slk at ${config.socketPath}: ${err instanceof Error ? err.message : String(err)}`);
    }
    if (stopping) break;
    await sleep(wait);
    wait = Math.min(wait * 2, 30000);
  }
}

await main();
