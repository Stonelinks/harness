import { expect, test } from "bun:test";
import { patch } from "./patch.js";

const root = "node_modules/@agentclientprotocol/codex-acp";
const { version } = await Bun.file(`${root}/package.json`).json();
const original = await Bun.file(`${root}/dist/index.js`).text();
const source = patch(original, version);

test("only the pinned adapter with unique, intact anchors", () => {
  expect(() => patch(original, "2.16.2")).toThrow();
  for (const bad of [
    "",
    original + original,
    source,
    original.replace("async answer(", "async other("),
    original.replace("Steering session requested", "Steering"),
    original.replace("The turn ended before Codex recorded", "Missing"),
    original.replace("if (turnStillActive &&", "if ("),
  ])
    expect(() => patch(bad, version)).toThrow();
});

// Run the actual patched request, answer and prompt methods without starting Codex.
function section(start, end) {
  const offset = source.indexOf(start);
  return source.slice(offset, source.indexOf(end, offset));
}
const { Forms, Agent, logs } = new Function(`
  const logs = [];
  const logger = {log: (...args) => logs.push(args)};
  const randomUUID5 = () => crypto.randomUUID();
  const RequestError = class extends Error {
    static requestCancelled() { return new RequestError("cancelled"); }
  };
  const toV2Failure = err => err;
  const errorText = err => err.message;
  const isAirClient = () => false;
  const isRecord2 = x => x && typeof x === "object";
  const toV2CreateElicitationResponse = x => x;
  const CreateElicitationResponse2 = { isAccept: x => x.action === "accept" };
  const AcpV2Connection = { of: () => null };
  const assertPromptContentSupported = () => {};
  ${section("function clientSupportsFormElicitation(", "function clientSupportsUrlElicitation(")}
  ${section("var USER_INPUT_NOTE_FIELD_SUFFIX", "var CodexElicitationHandler = class")}
  ${section("// src/CodexAsyncQuestions.ts", "// src/subagents/AcpSubagents.ts")}
  ${section("var SteeringQueue = class", "// src/ModelCatalog.ts")}
  ${section("var SteerLanding = class", "// src/JBUtils.ts")}
  ${section("function codexRunningTurnId(", "function stopReasonForUnownedTurn(")}
  ${section("function isNonSteerableTurnError(", "function parseExpectedActiveTurnMismatch(")}
  return { Forms: AsyncQuestionElicitations, logs, Agent: class {
    ${section("async executeOrQueueSteeringRequest(", "async startNewTurnFromSteering(")}
    ${section("isNoActiveTurnToSteerError(error62) {", "parseSessionSteerParams(params) {")}
    ${section("async prompt(params, signal, onTurnStarted", "async promptAfterReservation(")}
    ${section("async cancel(params, stopCodexTurn", "\n};")}
  } };
`)();

const accept = {
  action: "accept",
  content: { question_0: "X", question_1_note: "Z" },
};
const input = { sessionId: "s", prompt: [{ type: "text", text: "ask" }] };

function fixture(formTurns = true, request = input) {
  const { sessionId } = request;
  const caps = { elicitation: { form: {} }, _meta: { harness: { formTurns } } };
  const turns = [],
    requests = [],
    steers = [];
  const forms = new Forms(sessionId, caps, {
    createElicitation(request, signal) {
      const answer = Promise.withResolvers();
      requests.push({ request, signal, ...answer });
      return answer.promise;
    },
    sendReply(text) {
      steers.push(text);
    },
  });
  let released = false;
  const state = { sessionId, currentTurnId: null };
  const runner = Object.assign(new Agent(), {
    clientCapabilities: caps,
    assertSessionNotReloading() {},
    getSessionState: () => state,
    sessionIsClosing: () => false,
    steeringQueues: new Map(),
    pendingSteerLandings: new Map(),
    pendingTurnStarts: new Map(),
    runWithProcessCheck: (fn) => fn(),
    codexAcpClient: {
      steerTurn(request) {
        steers.push(request);
      },
      waitForSessionNotifications() {},
    },
    asyncQuestionsFor: () => forms,
    sessions: new Map([[sessionId, {}]]),
    asyncQuestions: new Map([[sessionId, forms]]),
    acquireTurnStartReservation: () => ({
      release() {
        released = true;
      },
    }),
    subagentAssociations: new Map(),
    activePrompts: new Map(),
    isRestrictedChild: () => false,
    cancelQueuedV2Prompts() {},
    interruptSessionTurn() {},
    async promptAfterReservation(params) {
      turns.push(params);
      if (params === request)
        forms.ask({
          id: "msg",
          questions: [
            { title: "A?", options: ["X", "Y"] },
            { title: "B?", options: ["Y", "Z"] },
          ],
        });
      return { stopReason: "end_turn", turn: turns.length };
    },
  });
  return { runner, forms, turns, requests, steers, released: () => released };
}

function openTurn(request = input) {
  const { sessionId } = request;
  const f = fixture(true, request);
  const { runner } = f;
  const finish = Promise.withResolvers();
  const prompt = runner.promptAfterReservation;
  runner.promptAfterReservation = async (params) => {
    const result = await prompt(params);
    if (result.turn === 1) {
      runner.activePrompts.set(sessionId, {
        inputKind: { kind: "prompt" },
        requestClientCancel() {},
      });
      runner.getSessionState().currentTurnId = "first";
      await finish.promise;
      runner.activePrompts.delete(sessionId);
      runner.getSessionState().currentTurnId = null;
    }
    return result;
  };
  const done = runner.prompt(request);
  const landing = () =>
    runner.pendingSteerLandings.get(f.steers[0].clientUserMessageId);
  return { ...f, done, finish: finish.resolve, landing };
}

test("an early accepted answer lands in the open turn without waiting for another question", async () => {
  const f = openTurn();
  f.forms.ask({ id: "another", questions: [{ title: "Answer?" }] });
  f.requests[1].resolve({
    action: "accept",
    content: { question_0: "private-choice" },
  });
  await Bun.sleep(0);
  expect(f.steers).toHaveLength(1);
  expect(f.steers[0].turnId).toBe("first");
  expect(f.steers[0].prompt[0].text).toContain("private-choice");
  expect(JSON.stringify(logs)).not.toContain("private-choice");
  f.landing().inserted();
  f.requests[0].resolve({ action: "decline" });
  await Bun.sleep(0);
  expect(f.released()).toBe(false);
  f.finish();
  expect((await f.done).turn).toBe(1);
  expect(f.turns).toHaveLength(1);
});

test("a closing turn consumes a landed answer or awaits exactly one confirmed miss", async () => {
  for (const result of ["landed", "dropped", "no turn", "ambiguous"]) {
    const f = openTurn();
    const ack = Promise.withResolvers();
    f.runner.codexAcpClient.steerTurn = (request) => {
      f.steers.push(request);
      return ack.promise;
    };
    f.requests[0].resolve(accept);
    await Bun.sleep(0);
    expect(f.steers).toHaveLength(1);
    const final = Promise.withResolvers();
    const turn = f.runner.promptAfterReservation;
    f.runner.promptAfterReservation = async (params) => {
      const response = await turn(params);
      await final.promise;
      return response;
    };
    if (result === "landed") f.landing().inserted();
    f.landing().ended(false);
    f.finish();
    await Bun.sleep(0);
    if (result === "landed") {
      ack.reject(new Error("lost reply"));
      expect((await f.done).turn).toBe(1);
      expect(f.turns).toHaveLength(1);
      continue;
    }
    expect(f.released()).toBe(false);
    expect(f.turns).toHaveLength(1);
    if (result === "ambiguous") {
      ack.reject(new Error("private"));
      await expect(f.done).rejects.toThrow(
        "Could not deliver the Codex form answer",
      );
      expect(f.turns).toHaveLength(1);
      continue;
    }
    if (result === "no turn") ack.reject(new Error("no active turn to steer"));
    else ack.resolve();
    await Bun.sleep(0);
    expect(f.turns[1].prompt).toEqual(f.steers[0].prompt);
    expect(f.released()).toBe(false);
    final.resolve();
    expect((await f.done).turn).toBe(2);
    expect(f.turns).toHaveLength(2);
  }
});

test("cancellation or disconnect drops queued answers without blocking another session", async () => {
  for (const disconnect of [true, false]) {
    const f = openTurn();
    const other = openTurn({ ...input, sessionId: "other" });
    other.runner.steeringQueues = f.runner.steeringQueues;
    other.runner.pendingSteerLandings = f.runner.pendingSteerLandings;
    f.forms.ask({ id: "queued", questions: [{ title: "Again?" }] });
    f.requests[0].resolve(accept);
    f.requests[1].resolve(accept);
    other.requests[0].resolve(accept);
    await Bun.sleep(0);
    expect(f.steers).toHaveLength(1);
    expect(other.steers[0].threadId).toBe("other");
    if (disconnect) f.forms.dispose();
    else await f.runner.cancel(input);
    f.landing().ended(true);
    f.finish();
    expect((await f.done).stopReason).toBe("cancelled");
    other.landing().inserted();
    other.finish();
    expect((await other.done).turn).toBe(1);
    await Bun.sleep(0);
    expect(f.steers).toHaveLength(1);
    expect(f.turns).toHaveLength(1);
  }
});

test("a late reply starts exactly one awaited text follow-up before releasing", async () => {
  const f = fixture();
  const done = f.runner.prompt(input);
  await Bun.sleep(0);
  expect(f.released()).toBe(false);
  expect(f.requests[0].request._meta.codex).toEqual({
    delivery: "async",
    harnessFormTurn: true,
  });
  f.requests[0].resolve(accept);
  expect((await done).turn).toBe(2);
  expect(f.released()).toBe(true);
  const text = f.turns[1].prompt[0].text;
  expect(text).toContain('"answer":"X"');
  expect(text).toContain('"answer":"Z"');
  expect(f.steers).toHaveLength(0);
});

test("without strict opt-in Codex keeps asynchronous steering", async () => {
  const f = fixture("true");
  await f.runner.prompt(input);
  expect(f.requests[0].request._meta.codex).toEqual({ delivery: "async" });
  f.requests[0].resolve(accept);
  await Bun.sleep(0);
  expect(f.steers).toHaveLength(1);
});

test("cancel or decline is final, an unusable answer is an explicit error", async () => {
  for (const action of ["cancel", "decline", "accept", "reject"]) {
    const f = fixture();
    const done = f.runner.prompt(input);
    if (action === "reject") f.requests[0].reject(new Error("private"));
    else f.requests[0].resolve({ action });
    if (action === "accept" || action === "reject")
      await expect(done).rejects.toThrow(
        "Could not deliver the Codex form answer",
      );
    else await done;
    expect(f.turns).toHaveLength(1);
    expect(f.steers).toHaveLength(0);
  }
});

test("a cancelled pending answer cannot leak to the next prompt", async () => {
  for (const rpc of [true, false]) {
    const f = fixture(),
      controller = new globalThis.AbortController();
    const done = f.runner.prompt(input, controller.signal);
    await Bun.sleep(0);
    if (rpc) await f.runner.cancel(input);
    else controller.abort();
    expect((await done).stopReason).toBe("cancelled");
    expect(f.requests[0].signal.aborted).toBe(true);
    const next = f.runner.prompt(input);
    f.requests[0].resolve(accept);
    f.requests[1].resolve({ action: "cancel" });
    await next;
    expect(f.turns).toHaveLength(2);
    expect(f.steers).toHaveLength(0);
  }
});

test("an answer can lead to another form under the same reservation", async () => {
  const f = fixture();
  const turn = f.runner.promptAfterReservation;
  f.runner.promptAfterReservation = async (params) => {
    const result = await turn(params);
    if (result.turn === 2) {
      f.forms.ask({ id: "next", questions: [{ title: "Again?" }] });
      f.requests[1].resolve({
        action: "accept",
        content: { question_0: "second" },
      });
    }
    return result;
  };
  const done = f.runner.prompt(input);
  f.requests[0].resolve(accept);
  expect((await done).turn).toBe(3);
  expect(f.turns[2].prompt[0].text).toContain('"answer":"second"');
  expect(f.steers).toHaveLength(0);
});

test("a failed original turn aborts pending requests", async () => {
  const f = fixture();
  const turn = f.runner.promptAfterReservation;
  f.runner.promptAfterReservation = async (params) => {
    await turn(params);
    throw new Error("interrupted");
  };
  await expect(f.runner.prompt(input)).rejects.toThrow("interrupted");
  expect(f.requests[0].signal.aborted).toBe(true);
  expect(f.released()).toBe(true);
});

test("typed end_turn failures before or after a form answer reject the prompt", async () => {
  for (const failedTurn of [1, 2]) {
    const f = fixture();
    const turn = f.runner.promptAfterReservation;
    f.runner.promptAfterReservation = async (params) => {
      const result = await turn(params);
      if (result.turn === failedTurn)
        result._meta = {
          jetbrains: { air: { sessionFailure: { message: "private" } } },
        };
      return result;
    };
    const done = f.runner.prompt(input);
    f.requests[0].resolve(accept);
    await expect(done).rejects.toThrow(
      "Could not deliver the Codex form answer",
    );
    expect(f.turns).toHaveLength(failedTurn);
    expect(f.released()).toBe(true);
  }
});

test("provider cancellation and disconnect discard pending answers", async () => {
  for (const disconnect of [false, true]) {
    const f = fixture();
    if (!disconnect) {
      const turn = f.runner.promptAfterReservation;
      f.runner.promptAfterReservation = async (params) => {
        await turn(params);
        return { stopReason: "cancelled" };
      };
    }
    const done = f.runner.prompt(input);
    if (disconnect) {
      await Bun.sleep(0);
      f.forms.dispose();
    }
    expect((await done).stopReason).toBe("cancelled");
    expect(f.requests[0].signal.aborted).toBe(true);
    f.requests[0].resolve(accept);
    expect(f.turns).toHaveLength(1);
    expect(f.released()).toBe(true);
  }
});
