# Left to build

Only ideas that save tokens or time. None of them is built, and what each would save is a judgement,
not a measurement.

The goal they serve: every agent is connected through MCP and does the work it is cheapest for.

- **An expensive model such as Opus** leads, and builds features and the important parts.
- **OpenCode and free command-line tools** do minor work: files, lint, small test failures.
- **The websites of ChatGPT, Claude, Gemini and Perplexity** do research and web search.

## Build first

1. **A short handover with finished work.** Changed files, branch, how it was checked and what was not
   tested, in a few fixed lines. The lead decides from those lines instead of reading the whole change.
   Now the `done` note is free text. *From ai-kanban, concord-mcp.*
2. **Continuing the old conversation.** An agent that `ob wake` starts again goes on where it stopped,
   instead of reading the project from the start each time. *From Multica, kanbots.*
3. **Work goes to whoever has the most of its plan left.** Needs the usage limits of more apps; only those
   of Codex are known now. *From agent-kanban.*
4. **A model and effort for each task.** A small model for lint, a better one for a hard bug. Now `ob wake`
   starts an agent with the same arguments every time. *From Orca.*

## Build next

5. **Fewer turns for news.** A message that only informs waits and arrives together with others; one
   that asks for something arrives at once. *From Nimbalyst, agent-room.*
6. **A cheap reviewer before the lead.** A second helper looks at finished work, and the lead sees only
   what is disputed. `ob check` already runs the tests. *From agent-task-board.*
7. **A warning when tasks touch the same files.** Shown when they are handed out, before two agents do
   work that has to be merged or done again. *From coordinationhub, concord-mcp.*
8. **Stopping work nobody needs.** End an agent that `ob wake` started when its task is cancelled or it
   runs too long. Now it goes on spending until it stops by itself. *From agent-task-board.*
9. **Research tasks that change nothing.** Marked read-only and given to the websites first, with the
   answer and its sources kept on the task so that nobody searches again. *From agent-kanban.*

## Later

10. **Notes tied to a file,** shown to whoever edits it, so that the same thing is not worked out twice.
    *From agenthub.*
11. **A checkpoint when a session is nearly full,** from which its replacement starts. *From agentcy.*
12. **What each agent and task cost.** Saves nothing by itself, but shows whether the rest does.
    *From Multica.*
13. **Messages pushed into a session by MCP Events,** without a hook. Waits for the apps to support it.
    *From agent-communication-mcp.*

## Dropped

Windows, phone apps, workflow canvases, sprints and epics, exports, further issue trackers and chat bots
do not serve the goal. The full list of 93 ideas is in `git show d948afd:docs/LEFT_OUT.md`.
