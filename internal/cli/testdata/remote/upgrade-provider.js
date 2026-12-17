// The Docker cutover test holds a real ACP turn open in the previous daemon.
import { appendFileSync, existsSync } from "node:fs";
import { homedir } from "node:os";
import { createInterface } from "node:readline";

const lines = createInterface({ input: process.stdin });
/** @param {object} msg */
const send = (msg) => process.stdout.write(JSON.stringify(msg) + "\n");
let resumed = false;
for await (const line of lines) {
  const { id, method, params } = JSON.parse(line);
  if (id === undefined) continue;
  let result = {};
  if (method === "session/new" || method === "session/resume") {
    resumed = method === "session/resume";
    result = {
      sessionId: "fixture",
      configOptions: [
        {
          type: "select",
          id: "model",
          name: "Model",
          category: "model",
          currentValue: "test",
          options: [],
        },
      ],
    };
  } else if (method === "session/prompt") {
    const text = params.prompt[0].text;
    appendFileSync(homedir() + "/executions", text + "\n");
    if (text === "legacy") {
      while (!existsSync(homedir() + "/release")) await Bun.sleep(50);
    }
    send({
      jsonrpc: "2.0",
      method: "session/update",
      params: {
        sessionId: "fixture",
        update: {
          sessionUpdate: "agent_message_chunk",
          content: { type: "text", text: resumed ? "resumed " + text : text },
        },
      },
    });
    result = { stopReason: "end_turn" };
  }
  send({ jsonrpc: "2.0", id, result });
}
