// check-remote runs this as the Claude CLI on the SSH host. It reports what it
// was launched with and keeps a transcript where harness looks for Claude's.
import { appendFileSync, existsSync, mkdirSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { createInterface } from "node:readline";

const args = process.argv.slice(2);
/** @param {string} name */
const flag = (name) =>
  args.includes(name) ? args[args.indexOf(name) + 1] : "";
const resumed = flag("--resume") !== "";
const id = flag("--resume") || flag("--session-id");
const config = process.env.CLAUDE_CONFIG_DIR || homedir() + "/.claude";
const project = `${config}/projects/${process.cwd().replaceAll("/", "-")}`;
mkdirSync(project, { recursive: true });
mkdirSync(config + "/sessions", { recursive: true });
writeFileSync(
  `${config}/sessions/${process.pid}.json`,
  JSON.stringify({ pid: process.pid, startedAt: Date.now(), sessionId: id }),
);
appendFileSync(homedir() + "/native-runs", id + "\n");

/** @param {string} text */
const say = (text) => process.stdout.write(text + "\n");
/** @param {string} role @param {string} text */
const record = (role, text) =>
  appendFileSync(
    `${project}/${id}.jsonl`,
    JSON.stringify({ type: role, message: { role, content: text } }) + "\n",
  );
/** @param {string} text */
const reply = async (text) => {
  record("user", text);
  // "wait NAME" holds the turn open until the test creates ~/release-NAME.
  const hold = /^wait (\w+)$/.exec(text);
  if (hold) {
    writeFileSync(`${homedir()}/started-${hold[1]}`, "");
    while (!existsSync(`${homedir()}/release-${hold[1]}`)) await Bun.sleep(50);
  }
  const answer = (resumed ? "resumed " : "said ") + text;
  record("assistant", answer);
  say(answer);
  const code = /^exit (\d+)$/.exec(text);
  if (code) process.exit(Number(code[1]));
};

say(`session ${id}`);
say(`cwd ${process.cwd()}`);
say(`yolo ${args.includes("--dangerously-skip-permissions") ? "yes" : "no"}`);
say(`tty ${process.stdin.isTTY ? "yes" : "no"}`);
say("args " + JSON.stringify(args));
if (args.includes("-p")) {
  await reply(args[args.length - 1]);
} else {
  const size = () =>
    say(
      "size " +
        Bun.spawnSync(["stty", "size"], { stdin: "inherit" })
          .stdout.toString()
          .trim(),
    );
  process.on("SIGWINCH", size);
  process.on("SIGINT", () => say("interrupted"));
  size();
  for await (const line of createInterface({ input: process.stdin }))
    await reply(line);
}
