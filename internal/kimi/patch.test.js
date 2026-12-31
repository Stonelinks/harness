import { expect, test } from "bun:test";
import { patch } from "./patch.js";

const source =
  "\t\t\tawait acpSession.init(() => this.resolveSessionMode?.(sessionId));\n\t\t\treturn acpSession;\n";
const air = { version: 1, capabilities: ["asyncTasks"] };
const root = "node_modules/@moonshot-ai/kimi-code";
const bundle = await Bun.file(`${root}/dist/app.mjs`).text();

test("only one intact anchor in the pinned bundle", async () => {
  const { version } = await Bun.file(`${root}/package.json`).json();
  expect(patch(bundle, version)).toContain("async_task_spawned");
  expect(() => patch(source, "2.10.1")).toThrow();
  for (const bad of ["", source + source, patch(source, version)])
    expect(() => patch(bad, version)).toThrow();
});

test("a turn ending during steer preparation refuses the prompt", async () => {
  // Force the race inside the pinned handler without timing a live reply.
  const [method] = bundle.match(/async steer\(blocks\) \{.*?\n\t\t\}/s);
  const session = new Function(`return ({${method}})`)();
  let driver = {};
  session.steerableDriver = () => driver;
  session.preparePromptContent = async (blocks) => blocks;
  const pending = session.steer([{ type: "text", text: "late" }]);
  driver = undefined;
  expect(await pending).toEqual({
    outcome: "promptRequired",
    reason: "noRunningTurn",
  });
});

async function fixture(cap = air) {
  const updates = [];
  let send;
  const bus = {
    subscribe(event, fn) {
      expect(event).toBe("core");
      send = (type, data, agentId = "main") =>
        fn({ agentId, event: { type, ...data } });
    },
  };
  const session = {
    init() {},
    subscriptions: [],
    resolveMainAgentBus: () => bus,
    dispatchUnscoped: (fn) => fn(),
    emit: ({ update }) => updates.push(update),
  };
  const wire = new Function(
    "acpSession",
    "CoreLoopEvent",
    "acpToolCallId",
    `return (async () => {${patch(source, "2.12.0")}})()`,
  );
  const clientCapabilities = { _meta: { jetbrains: { air: cap } } };
  await wire.call(
    { clientCapabilities },
    session,
    "core",
    (t, c) => t + ":" + c,
  );
  function shell(taskId, detached = true, name = "Bash", agent) {
    send("tool.started", { taskId, toolCall: { name }, args: "secret" }, agent);
    send("tool.ended", { taskId, detached, turnId: 1, toolCallId: "call" });
  }
  function complete(taskId, status = "completed", type = "succeeded") {
    const origin = { kind: "task", taskId, status };
    const attributes = { origin, promptId: "p" + taskId };
    const message = { attributes, content: "secret" };
    send("tool.async_ended", { taskId, message, outcome: { type } });
    return message;
  }
  function end(turnId, type = "done", continuation) {
    send("turn.ended", { turnId, outcome: { type }, continuation });
  }
  return { updates, send, shell, complete, end };
}

test("strict opt-in and detached main Bash only", async () => {
  const wrong = { version: 1, capabilities: "asyncTasks" };
  for (const cap of [null, {}, { ...air, version: "1" }, wrong])
    expect((await fixture(cap)).send).toBeUndefined();
  const { shell, complete, updates } = await fixture();
  shell("a", false);
  shell("b", true, "Read");
  shell("c", true, "Bash", "child");
  complete("a");
  expect(updates).toEqual([]);
});

test("handoff after end_turn has no idle gap", async () => {
  const { shell, complete, updates, send, end } = await fixture();
  shell("private");
  end(1);
  expect(updates).toHaveLength(1);
  const message = complete("private");
  send("turn.started", { message, trigger: "notify", turnId: 2 });
  end(2);
  const [s, t] = updates;
  expect(s.toolCallId).toBe("1:call");
  expect(s.taskType).toBe("shell");
  expect(t.taskType).toBe("turn");
  expect(t.asyncTaskId).not.toBe(s.asyncTaskId);
  expect(updates.slice(2)).toEqual(
    [s, t].map(({ asyncTaskId }) => ({
      sessionUpdate: "async_task_state_update",
      asyncTaskId,
      state: "completed",
    })),
  );
  expect(JSON.stringify(updates)).not.toMatch(/secret|private/);
});

test("independent completions and cancellation", async () => {
  const { shell, complete, updates, send, end } = await fixture();
  shell("a");
  shell("b");
  const message = complete("b", "timed_out");
  complete("a", "killed", "aborted");
  end(1, "done", "turn");
  send("prompt.canceled", { promptId: "pa", canceled: true });
  send("turn.started", { turnId: 2, trigger: "notify", message });
  end(2, "aborted");
  const states = updates.filter((u) => u.state);
  expect(states.map((u) => [u.asyncTaskId, u.state])).toEqual([
    [updates[1].asyncTaskId, "failed"],
    [updates[0].asyncTaskId, "stopped"],
    [updates[4].asyncTaskId, "stopped"],
    [updates[2].asyncTaskId, "stopped"],
  ]);
});

test("no continuation retires pending turns", async () => {
  const { shell, complete, end, updates } = await fixture();
  shell("a");
  complete("a", "completed", "failed");
  end(1, "aborted");
  expect(updates.slice(2).map((u) => u.state)).toEqual(["failed", "stopped"]);
});
