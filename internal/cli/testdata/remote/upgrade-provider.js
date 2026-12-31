// The Docker cutover test holds a real ACP turn open in the previous daemon.
import { appendFileSync, existsSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { TextEncoder } from "node:util";
import { createInterface } from "node:readline";

const lines = createInterface({ input: process.stdin });
/** @param {object} msg */
const send = (msg) => process.stdout.write(JSON.stringify(msg) + "\n");
let resumed = false;
let servers;
const reader = lines[Symbol.asyncIterator]();
for await (const line of reader) {
  const { id, method, params } = JSON.parse(line);
  if (id === undefined) continue;
  let result = {};
  if (method === "session/new" || method === "session/resume") {
    resumed = method === "session/resume";
    if (resumed && params.sessionId !== "fixture")
      throw new Error("wrong provider session ID");
    servers = params.mcpServers;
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
    let text = params.prompt[0].text;
    if (text === "form") {
      send({
        jsonrpc: "2.0",
        id: 91,
        method: "elicitation/create",
        params: {
          sessionId: "fixture",
          toolCallId: "test-form",
          mode: "form",
          message: "Which color?",
          requestedSchema: {
            type: "object",
            properties: { choice: { type: "string" } },
          },
        },
      });
      const reply = JSON.parse((await reader.next()).value);
      if (reply.id !== 91 || !reply.result)
        throw new Error("missing form answer");
      text =
        reply.result.content?.choice ?? reply.result._meta?.harness?.reason;
    }
    if (text === "recall") {
      const server = servers.find((s) => s.name === "harness");
      if (JSON.stringify(server).includes("private-bank"))
        throw new Error("bank leaked");
      const call = {
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: { name: "recall", arguments: { query: "fixture" } },
      };
      const { stdout } = Bun.spawnSync([server.command, ...server.args], {
        stdin: new TextEncoder().encode(JSON.stringify(call) + "\n"),
        env: {
          ...process.env,
          ...Object.fromEntries(
            server.env.map(({ name, value }) => [name, value]),
          ),
        },
      });
      text = JSON.parse(stdout.toString()).result.content[0].text;
    }
    appendFileSync(homedir() + "/executions", text + "\n");
    // "hang" never answers: the SSH transport check cancels it and expects
    // this process to be gone.
    if (text === "hang")
      writeFileSync(homedir() + "/hang.pid", `${process.pid}`);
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
    while (text === "hang") await Bun.sleep(1000);
    result = { stopReason: "end_turn" };
  }
  send({ jsonrpc: "2.0", id, result });
}
