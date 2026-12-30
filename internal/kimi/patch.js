// Copied into Kimi's wireSession. Keep the function self-contained.
function trackTasks(session, client, CoreLoopEvent, acpToolCallId) {
  const air = client?._meta?.jetbrains?.air;
  if (
    air?.version !== 1 ||
    !Array.isArray(air.capabilities) ||
    !air.capabilities.includes("asyncTasks")
  )
    return;

  const bash = new Set();
  const shells = new Map();
  const pending = new Set();
  const turns = new Map();

  function emit(update) {
    session.dispatchUnscoped(() =>
      session.emit({ sessionId: session.sessionId, update }),
    );
  }

  function spawn(taskType, name, toolCallId) {
    const asyncTaskId = globalThis.crypto.randomUUID();
    emit({
      sessionUpdate: "async_task_spawned",
      asyncTaskId,
      taskType,
      name,
      description: name,
      canStop: false,
      showInTranscript: false,
      ...(toolCallId && { toolCallId }),
    });
    return asyncTaskId;
  }

  function finish(asyncTaskId, state) {
    emit({ sessionUpdate: "async_task_state_update", asyncTaskId, state });
  }

  function terminal(outcome, status) {
    if (outcome === "aborted" || status === "killed") return "stopped";
    if (status && status !== "completed") return "failed";
    return outcome === "done" || outcome === "succeeded"
      ? "completed"
      : "failed";
  }

  function onEvent({ agentId, event: e }) {
    if (agentId !== "main") return;
    const { taskId, turnId } = e;
    const { origin, promptId } = e.message?.attributes ?? {};
    if (e.type === "tool.started") {
      if (taskId != null && e.toolCall.name === "Bash") bash.add(taskId);
    } else if (e.type === "tool.ended") {
      if (!bash.delete(taskId) || !e.detached) return;
      const call = acpToolCallId(turnId, e.toolCallId);
      shells.set(taskId, spawn("shell", "Background Bash", call));
    } else if (e.type === "tool.async_ended") {
      const id = shells.get(taskId);
      if (!shells.delete(taskId)) return;
      // Reserve the follow-up before the client can see zero open tasks.
      if (origin?.kind === "task") {
        pending.add({ taskId, promptId, id: spawn("turn", "Bash follow-up") });
      }
      finish(id, terminal(e.outcome.type, origin?.status));
    } else if (e.type === "turn.started") {
      if (e.trigger !== "notify" || origin?.kind !== "task") return;
      for (const task of pending) {
        const matches = promptId != null && task.promptId === promptId;
        if (!matches && task.taskId !== origin.taskId) continue;
        pending.delete(task);
        turns.set(turnId, task.id);
        break;
      }
    } else if (e.type === "prompt.canceled") {
      if (e.canceled === false && e.startingTurnId == null) return;
      for (const task of pending) {
        if (e.promptId == null || task.promptId !== e.promptId) continue;
        pending.delete(task);
        finish(task.id, "stopped");
      }
    } else if (e.type === "turn.ended") {
      const id = turns.get(turnId);
      if (turns.delete(turnId)) finish(id, terminal(e.outcome.type));
      if (e.continuation !== "turn") {
        for (const task of pending) finish(task.id, "stopped");
        pending.clear();
      }
    }
  }

  const bus = session.resolveMainAgentBus(session.sessionId);
  session.subscriptions.push(bus.subscribe(CoreLoopEvent, onEvent));
}

export function patch(source, version) {
  if (version !== "2.10.1") throw new Error("Expected Kimi 2.10.1");
  const init =
    "\t\t\tawait acpSession.init(() => this.resolveSessionMode?.(sessionId));";
  const parts = source.split(init);
  if (
    parts.length !== 2 ||
    !parts[1].startsWith("\n\t\t\treturn acpSession;\n")
  )
    throw new Error("Expected one Kimi wireSession anchor");
  const args =
    "(acpSession, this.clientCapabilities, CoreLoopEvent, acpToolCallId);";
  return parts.join(`${init}\n\t\t\t(${trackTasks.toString()})${args}`);
}

if (import.meta.main) {
  const dir = process.argv[2];
  const { version } = await Bun.file(`${dir}/package.json`).json();
  const file = Bun.file(`${dir}/dist/main.mjs`);
  await Bun.write(file, patch(await file.text(), version));
}
