import { readFileSync } from "node:fs";
import childProcess from "node:child_process";
import { syncBuiltinESMExports } from "node:module";
import { pathToFileURL } from "node:url";

// Supervise the real detached uploads only in this fixture. HTTP capture can
// precede checkpoint/queue cleanup; awaiting close prevents TempDir removal
// from racing the worker's final disk writes on any platform.
const spawn = childProcess.spawn;
const workers = new Set();
const workerExits = [];
childProcess.spawn = (...args) => {
  const child = spawn(...args);
  workers.add(child);
  workerExits.push(new Promise(resolve => {
    let error;
    child.once("error", value => { error = value; });
    child.once("close", (code, signal) => {
      workers.delete(child);
      resolve({ code, signal, error });
    });
  }));
  return child;
};
syncBuiltinESMExports();

function terminateWorkers() {
  for (const child of workers) child.kill("SIGKILL");
}

async function waitForWorkers() {
  for (const child of workers) child.ref();
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    terminateWorkers();
  }, 10000);
  try {
    const exits = await Promise.all(workerExits);
    if (timedOut) throw new Error("Native fixture upload worker timed out");
    if (exits.some(exit => exit.error || exit.code !== 0 || exit.signal)) {
      throw new Error("Native fixture upload worker did not exit successfully");
    }
  } finally {
    clearTimeout(timer);
  }
}

const { default: install } = await import(pathToFileURL(process.argv[2]).href);
const fixture = JSON.parse(readFileSync(new URL("./privacy-native.json", import.meta.url), "utf8"));
const hooks = new Map();
install({ on: (name, callback) => hooks.set(name, callback) });

const ctx = {
  cwd: "/synthetic/privacy-validation",
  sessionManager: { getSessionId: () => fixture.session_id },
};
const emit = async (name, event = {}) => hooks.get(name)?.(event, ctx);

let now = fixture.started_at;
Date.now = () => now;
try {
  await emit("session_start");
  await emit("agent_start");
  for (const event of fixture.events) {
    now = event.at;
    switch (event.type) {
      case "input":
        await emit("message_start", { message: event.message });
        break;
      case "context":
        await emit("context", { messages: event.messages });
        break;
      case "turn_start":
        await emit("turn_start", { timestamp: now });
        await emit("before_provider_request");
        break;
      case "assistant":
        await emit("message_end", { message: event.message });
        break;
      case "tool_start":
        await emit("tool_execution_start", {
          toolCallId: event.call_id,
          toolName: event.name,
          args: event.args,
        });
        break;
      case "tool_end":
        await emit("tool_execution_end", {
          toolCallId: event.call_id,
          toolName: event.name,
          result: { content: event.result },
          isError: event.is_error,
        });
        break;
    }
  }
  now = fixture.ended_at;
  await emit("agent_end");
  await emit("agent_settled");
} catch (error) {
  terminateWorkers();
  throw error;
} finally {
  await waitForWorkers();
}
