// Copied into CodexAgent.prompt. Keep its reservation until the last reply.
async function promptWithForms(params, signal, onTurnStarted, insertion, uuid) {
  const { sessionId } = params;
  const forms = this.asyncQuestionsFor(this.getSessionState(sessionId));
  const stopped = Promise.withResolvers();
  const delivery = new globalThis.AbortController();
  forms.stopTurn = () => {
    delivery.abort();
    stopped.resolve();
  };
  signal?.addEventListener("abort", forms.stopTurn);
  forms.answers = [];
  forms.steer = async (text) => {
    if (delivery.signal.aborted || signal?.aborted) return null;
    if (!this.activePrompts.has(sessionId)) return text;
    // Require recorded insertion. Only this reservation may start a follow-up.
    const { outcome } = await this.executeOrQueueSteeringRequest(
      {
        sessionId,
        prompt: [{ type: "text", text }],
        _meta: { steering: { idleBehavior: "promptRequired" } },
        harnessFormAnswer: true,
      },
      { messageId: uuid(), signal: delivery.signal },
    );
    if (outcome === "injected") return "";
    return outcome === "promptRequired" ? text : null;
  };
  try {
    let result = await this.promptAfterReservation(
      params,
      signal,
      onTurnStarted,
      insertion,
    );
    if (!forms.answers.length) return result;
    for (;;) {
      if (result.stopReason === "cancelled") return result;
      // The adapter can report a failed turn as end_turn.
      if (
        result.stopReason !== "end_turn" ||
        result._meta?.jetbrains?.air?.sessionFailure
      )
        throw new Error("Could not deliver the Codex form answer");
      if (!forms.answers.length) return result;
      const text = await Promise.race([forms.answers.shift(), stopped.promise]);
      if (delivery.signal.aborted || signal?.aborted)
        return { stopReason: "cancelled" };
      if (text === null)
        throw new Error("Could not deliver the Codex form answer");
      // Declining or dismissing a question doesn't start a new turn.
      if (text)
        result = await this.promptAfterReservation(
          { sessionId, prompt: [{ type: "text", text }] },
          signal,
        );
    }
  } finally {
    signal?.removeEventListener("abort", forms.stopTurn);
    delivery.abort();
    forms.stopTurn = forms.steer = forms.answers = undefined;
    forms.dispose();
  }
}

export function patch(source, version) {
  if (version !== "2.16.1") throw new Error("Expected codex-acp 2.16.1");
  function replace(anchor, replacement) {
    const parts = source.split(anchor);
    if (parts.length !== 2)
      throw new Error("Expected one codex-acp anchor: " + anchor);
    source = parts.join(replacement);
  }
  const call =
    "const response = await this.promptAfterReservation(params, signal, onTurnStarted, insertion);";
  replace(
    call,
    `const response = this.clientCapabilities?._meta?.harness?.formTurns === true
        ? await (${promptWithForms.toString()}).call(this, params, signal, onTurnStarted, insertion, randomUUID5)
        : await this.promptAfterReservation(params, signal, onTurnStarted, insertion);`,
  );
  const ask =
    "void this.client.createElicitation(request, pending.signal).then(";
  replace(
    ask,
    `if (this.answers) {
      request._meta.codex.harnessFormTurn = true;
      const steer = this.steer;
      this.answers.push(this.client.createElicitation(request, pending.signal)
        .then(response => this.requests.get(message.id) === pending && !pending.signal.aborted
          ? this.answer(message, questions, response, steer) : null)
        .catch(() => null)
        .finally(() => {
          if (this.requests.get(message.id) === pending) this.requests.delete(message.id);
        }));
      return;
    }
    ${ask}`,
  );
  replace(
    "async answer(message, questions, response) {",
    "async answer(message, questions, response, steer) {",
  );
  const empty = "if (replies.length === 0) return;";
  replace(
    empty,
    `if (steer) {
      if (response.action === "cancel" || response.action === "decline") return "";
      if (response.action !== "accept" || !replies.length) return null;
      return steer(formatAsyncQuestionReply(replies));
    }
    ${empty}`,
  );
  const dispose =
    "for (const request of this.requests.values()) request.abort();";
  replace(
    dispose,
    `this.stopTurn?.();
    ${dispose}`,
  );
  const cancel =
    "this.activePrompts.get(params.sessionId)?.requestClientCancel();";
  replace(
    cancel,
    `this.asyncQuestions.get(params.sessionId)?.stopTurn?.();
    ${cancel}`,
  );
  const log = 'logger.log("Prompt received", {';
  replace(
    log,
    `if (!this.asyncQuestions.get(params.sessionId)?.answers) ${log}`,
  );
  const steerLog = 'logger.log("Steering session requested", {';
  replace(steerLog, `if (!params.harnessFormAnswer) ${steerLog}`);
  // Acknowledged but dropped on close is a confirmed miss. Transport errors aren't.
  const missed =
    'throw RequestError.internalError(void 0, "The turn ended before Codex recorded the user message");';
  replace(
    missed,
    `if (params.harnessFormAnswer) return false;
    ${missed}`,
  );
  replace(
    "if (turnStillActive && !this.isNoActiveTurnToSteerError(error62)",
    "if ((turnStillActive || params.harnessFormAnswer) && !this.isNoActiveTurnToSteerError(error62)",
  );
  return source;
}

if (import.meta.main) {
  const dir = "node_modules/@agentclientprotocol/codex-acp";
  const { version } = await Bun.file(`${dir}/package.json`).json();
  const file = Bun.file(`${dir}/dist/index.js`);
  await Bun.write(process.argv[2], patch(await file.text(), version));
}
