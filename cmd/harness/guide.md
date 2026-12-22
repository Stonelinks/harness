harness runs every coding agent CLI on this machine (and on machines set up for it) behind one command and one tier ladder. Use it to hand work to another agent, to get a view that is not your own, and to spend the right amount of model on each task. Exact syntax is under Commands and Tools below; this part is about when to reach for them.

## Delegate work you do not need to do yourself

Hand a task to another agent when it is self-contained: a search across a large codebase, a refactor with a clear definition of done, a test run and its triage, research that would fill your own context. From a shell use `harness delegate`; if you have the `delegate` tool, use that.

The other agent starts with nothing. It sees none of this conversation, so the prompt must carry the goal, the relevant paths, what is already known, and what a finished answer looks like. Ask for the result in the shape you need, because its final reply is all you get back.

Its turn ends when it replies, and nothing wakes it afterwards. An agent that starts a long command in the background and replies "I will wait for it" has abandoned that work. For anything slow, tell it to wait in the foreground and reply only with the result. If a delegation does come back unfinished, continue its session and say so; do not start over.

Delegations can nest three deep. An agent that was itself delegated to hands work on with `harness delegate` from its shell.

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

Every run and delegation names its session. When the same agent should do more (fix what its review found, answer a follow-up, take the next step), continue that session instead of starting a new one and explaining everything again. The agent keeps what it learned, and the follow-up prompt can be short. A continued session keeps its harness, model, directory and machine.

Start a new session when the task is unrelated, or when you want a view that is not coloured by the earlier turns.

## Run on another machine

Work that needs another machine's files, hardware, network position or spare capacity can be delegated there. `harness remote list` shows the machines that are ready. Name the machine and a working directory on it; paths in your prompt must be that machine's paths. A person can also open an agent there in its own interface, or give it one prompt. A resumed or continued session goes back to the machine it ran on, whichever way it started.

An SSH alias such as `example-build` can connect to a machine whose hostname is `worker-01.example.org`. When dispatching, include the expected checkout and any required host identity checks. If the names differ, verify the destination through the requested SSH connection and check the working directory and repository. Continue only when the target is verified. Stop and report any failed check or unresolved mismatch.

## Recall before you start

Every conversation any harness has on this machine is saved to one shared memory. Before work that may have history (a project's conventions, an earlier decision, how a problem was solved last time), search it with the `recall` tool. Nothing needs saving by hand.

`harness history` searches past sessions by their text when you need a specific conversation and its session to continue.

## Permissions

Runs bypass each CLI's permission prompts and sandbox by default. Pass the safe flag when delegating anything that should not act freely, such as work in a directory you do not own.
