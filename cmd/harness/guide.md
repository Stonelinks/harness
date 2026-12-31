harness runs every coding agent CLI on this machine (and on machines set up for it) behind one command and one tier ladder. Use it to hand work to another agent, to get a view that is not your own, and to spend the right amount of model on each task. Exact syntax is under Commands and Tools below; this part is about when to reach for them.

## Delegate work you do not need to do yourself

Hand a task to another agent when it is self-contained: a search across a large codebase, a refactor with a clear definition of done, a test run and its triage, research that would fill your own context. Choose the permission level first. For an unattended task, use `harness run` with the appropriate permission flags in Commands below. The `delegate` tool inherits the server’s permission mode.

The other agent starts with nothing. It sees none of this conversation, so the prompt must carry the goal, the relevant paths, what is already known, and what a finished answer looks like. Ask for the result in the shape you need, because its final reply is all you get back.

Its turn ends when it replies, and nothing wakes it afterwards. An agent that starts a long command in the background and replies "I will wait for it" has abandoned that work. For anything slow, tell it to wait in the foreground and reply only with the result. If a resumable delegation comes back unfinished, continue its session and describe the remaining work.

Default delegations can nest three deep. Isolated workers have no built-in delegation tool.

## Ask a question during delegation

When a decision blocks you, use your native question tool and group related choices into one form. A delegator can answer within the person's instructions or pass the question up. Never use a form to request credentials or to grant tool permissions.

A client that advertises MCP form elicitation can answer a delegated ACP worker, including a remote worker or a continued session. Without a responder, the worker gets an immediate decline. This includes command-line delegation and a nested command with no form channel. Explain the blocker in your reply instead of asking repeatedly. Native runs use the provider's own interface.

## Verify with a different agent

Do not ask the model that wrote something to check it. Give finished work to a different harness for review: if you are Claude, send it to codex or kimi, and the reverse. A reviewer from another model family catches what you are blind to. State what was changed and what would count as wrong, and ask for findings, not a rewrite.

For a decision that matters, ask two different harnesses the same question and compare the answers before you act.

## Choose the tier for the task

Every harness takes the same four tiers, and the Tiers table below shows the model and effort each one maps to today (`harness tiers` prints it live). Start low and climb:

- easy: lookups, summaries, mechanical edits, anything with an obvious right answer.
- medium: ordinary implementation and review.
- hard: the default; design questions, subtle bugs, work across several files.
- max: only when a hard attempt fell short or the cost of being wrong is high.

A cheap first pass that fails costs less than starting every task at the top.

## Continue a conversation, do not restart it

When history is enabled, use the session ID from a resumable task. Safe ACP tasks are single turns. When the same agent should do more (fix what its review found, answer a follow-up, take the next step), continue that session instead of starting a new one and explaining everything again. The agent keeps what it learned, and the follow-up prompt can be short. A continued session keeps its harness, model, directory and machine.

Start a new session when the task is unrelated, or when you want a view that is not coloured by the earlier turns.

## Run on another machine

Work that needs another machine's files, hardware, network position or spare capacity can be delegated there. `harness remote list` shows the machines that are ready. Name the machine and a working directory on it; paths in your prompt must be that machine's paths. A person can also open an agent there in its own interface, or give it one prompt. A resumed or continued session goes back to the machine it ran on, whichever way it started.

An SSH alias such as `example-build` can connect to a machine whose hostname is `worker-01.example.org`. When dispatching, include the expected checkout and any required host identity checks. If the names differ, verify the destination through the requested SSH connection and check the working directory and repository. Continue only when the target is verified. Stop and report any failed check or unresolved mismatch.

## Recall before you start

When memory is configured, agents can search a shared bank of earlier conversations. Before work that may have history (a project's conventions, an earlier decision, how a problem was solved last time), search it with the `recall` tool. Nothing needs saving by hand.

`harness history` searches past sessions by their text when you need a specific conversation and its session to continue.

## Permissions

The default run bypasses provider permission prompts. For unattended planning, review or investigation, request safe mode. The checkout stays read-only and the worker gets a private temporary directory. For an authorized implementation, use a native one-shot run and request both safe mode and workspace writes. Select the intended checkout explicitly. The exact flags appear in Commands below. On Linux, protect project-specific runtime directories by naming each relative path as read-only. Repeat the write opt-in and any protected directories for each follow-up that needs edits.

For safe Codex tasks, name the provider explicitly and include the relevant text. Its file tools cannot run inside the unattended sandbox, so automatic safe selection skips it and workspace writes are unavailable. Claude and Antigravity can refuse unattended edits that require approval. Kimi has completed workspace edits in tested configurations.

Provider checks can still deny actions. Inspect the result, diff and checks before accepting work, even on exit zero. Never remove the safety flags to retry a denial. If the machine or provider cannot enforce the requested scope, report the specific blocker. Interactive safe mode leaves decisions to the provider and the person at the terminal.

Safe local delegation is for fresh read-only tasks. Use a native one-shot run for a remote safe task, a continued isolated session or an implementation. Safe workers use an isolated profile. Their built-in MCP tools support guidance and recall where available, without nested delegation. The filesystem boundary does not prevent reads, network calls or effects through an external service. Give workers only trusted tools and appropriate data.
