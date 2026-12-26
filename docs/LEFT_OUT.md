# Left out

Ideas from the tools Open-Board was compared with that are not built, by repository. The aim is that
all agents can talk to each other and share work, so whatever does not serve that stays here until
someone asks for it. Numbers stay the same, so an idea can be asked for by its number.

"Built once" marks a feature that was removed again to keep the program small. `git show 5258b47`
and `git show 3c2f5a4` have the code.

## Worth another look first

- 19 Independent review before a task counts as done.
- 28 New messages pushed into the session by MCP Events, once clients support it.
- 41 Answers that stay hidden until everyone has given theirs.
- 65 Notes tied to one file, shown to whoever edits it.
- 75 Checking that tasks handed out together do not touch the same files.

## bcurts/agentchattr

1. Extras of its web page.
2. Scheduled prompts.
3. Scripted conversations between several agents.
4. Typing into the terminal of another app.

## emanuele-em/kanzo

5. One board for several computers on the local network. `ob share` covers part of this.
6. Browser notification when an agent needs its user.
7. Task filters such as `tag:bug -status:done`, and tags.
8. Images on tasks.
9. Columns for a backlog and for work that will not be done.
10. Export to Markdown or JSON.
11. Start at login, and updating itself.

## denfry/agent-sync

12. Files attached to a task and locked when it is claimed.
13. A reason on each lock.
14. Expiry times on locks. Here a lock ends with its session.
15. Appending to a shared file under a lock.
16. Replies grouped into threads.
17. Percentage done on tasks.
18. Claiming a task by itself when a session starts.

## davidcjw/agent-task-board

19. Independent review before a task counts as done: the checks of the project and a fresh reviewer.
20. Resuming the original session when its work is reopened.
21. Closing a task when its pull request is merged.
22. Success rate, duration and cost of each task.
23. Ending the process of an agent whose task was cancelled.
24. A time limit for each run.
25. Archiving finished tasks.
26. Telegram bot.
27. An agent that looks through repositories and proposes tasks.

## mkXultra/agent-communication-mcp

28. MCP Events, which push a message into the session without a hook.
29. Waits without an end.
30. A notice when everyone has been waiting for half an hour.
31. Files attached to messages.
32. A hosted server with accounts.
33. Joining and leaving rooms, with another name in each.
34. Clearing a room, and statistics about it.

## Get-Concord-AI/concord-mcp

35. Evidence with finished work: changed files, tests, risks.
36. Declaring files when claiming a task, with a warning on overlap.
37. Telemetry and a dashboard in the terminal.

## agentcy

38. Curated notes that are flagged when the code they quote changes.
39. Exporting a conversation to Markdown.
40. A terminal interface.
41. Answers that stay hidden until everyone has given theirs, so that nobody copies the first.
42. A checkpoint that a replacement session starts from.
43. Images and text files on the board.
44. Read-only workers started through plugins.
45. Token counts and a warning when a context is nearly full.
46. Usage limits of Claude Code. Those of Codex are shown.
47. Asking the user before a conversation is closed.
48. Approvals through Slack. Built once.

## gastownhall/beads

49. Epics: a task with parts and their progress.
50. Templates for whole workflows.
51. Finding tasks that commits name but that are still open.
52. Labels and a query language for tasks.
53. Linking a task to the one during which it was found.
54. Summarising old closed tasks.
55. A list of questions that wait for a person.
56. Checking and merging `.claude/rules` files.
57. Issues of GitLab, Jira, Linear, Azure DevOps and Notion. Built once; GitHub stayed.
58. Branches of the board to plan in. Built once.

## aiden-guan/agenthub

59. Locks that several agents can share, for files everyone appends to.
60. Locking a file by itself when it is edited. Here an overlap is pointed out instead.
61. Refusing edits while the board is down.
62. The commit guard for merges, rebases and cherry-picks as well.
63. Running a hook that was there before next to the commit guard. Here the line to add is printed.
64. A warning when another tool has removed the commit guard.
65. Notes tied to one file, shown to whoever edits it.
66. Recording branch and commit when a task is finished.

## khan-umirzakoff/agent-crosstalk

67. A window that lists and shows the sessions of every app.
68. Finding and continuing old sessions of each app.
69. Starting a new session in an app with a first message. `ob launch` covers part of this.
70. Waking sessions of Hermes and of the Antigravity app. `ob wake` starts the `agy` command line only.

## Antles/ai-kanban

71. Checking the exact commit handed in, in a clean folder. `ob check` runs in the folder the helper works in.
72. A plan, build and review loop that runs until a second agent agrees that the goal is met.
73. A handover form: branch, commit, how to verify, what was not tested. The `done` note is free text.
74. Epics, sprints and milestones.

## IronAdamant/coordinationhub

75. Checking that the file scopes of tasks handed out together do not overlap.
76. Refusing edits in an area whose plan was replaced.
77. Locks on a range of lines.

## stablyai/orca and multica-ai/multica

78. Choosing model and effort for each task handed out. `ob wake` takes fixed arguments after `--`.
79. Limits on how deep workers may start further workers. Here `ob wake` has an hourly limit for each agent.
80. A leader with written descriptions of what each member is good at. Roles cover the simple case.
81. What each run cost, by agent and by task.

## rainyflash/agent-room

82. Waiting for a pause in the conversation before waking an agent.
83. Encrypted rooms shared between accounts and machines.

## Desktop apps and boards

For these, only the code that connects agents was read: `cline/kanban`, `BloopAI/vibe-kanban`,
`generalaction/emdash`, `getpaseo/paseo`, `leodavinci1/kanbots`, `nimbalyst/nimbalyst`,
`ParadevAI/Paradev`, `toby1123yjh/vibe-studio`, `lzhgus/agent-kanban` and `wolfego/agent-messenger`.

84. An own window with terminals, diffs, previews and merging for each agent.
85. Drawing a workflow of agents on a canvas.
86. A phone app.
87. Error reports from Sentry as tasks.
88. A limit on how many tasks may be in progress in each column.
89. Interrupting an agent in the middle of a turn (Paseo, Nimbalyst). Mail reaches it between steps.
90. Giving a task to whichever agent has the most of its plan left (agent-kanban).
91. Tasks marked read-only, for research and review (agent-kanban).
92. Continuing the same conversation when a closed agent is started again (Multica, kanbots).
93. Marking a message as an instruction or as information, and sending the latter in batches (Nimbalyst).

## Not listed

`mcp_agent_mail`, `mcp_agent_mail_rust` and `agentchat` were reviewed before this list was kept.
Nothing is left to take from `ai-chatroom`, `agentboard`, `agent-claim-mcp` and `claude-squad`, judging
by their introductions, or from `igorsyrbu/openboard`, whose agents share tasks but cannot write to
each other.
