# Design of the Rust version

Goal: the lead spends its tokens on planning and hard code. Everything else runs in parallel on the
cheapest worker that passes the check.

## Measured before the rewrite (Go, Windows, 20 cores)

| What | Value |
| --- | --- |
| Process start | 16 ms |
| MCP call, median | 2.7 to 2.8 ms |
| Memory | 21 MB |
| Tool list | 3,290 bytes |
| One-word Copilot worker | 10.7 s, 1 premium request |

The board's own speed was never the limit. The limits were one process per worker name, cold workers,
a 60 second wake cooldown, and free-text results that the lead had to investigate.

## Rules

1. The lead sends a whole plan in one call and waits in one call. It never polls.
2. A step that needs no model runs as a plain command.
3. Each writer works in its own git worktree. Isolation does not depend on hooks, which may be disabled.
4. A result is a receipt of fixed fields, about 100 tokens. Logs and diffs stay on disk until asked for.
5. A failed check goes back to the same worker with only the error lines. After two failures the task
   moves up one tier.
6. Branches merge one at a time, each checked again after the merge.

## Trust

- The daemon binds 127.0.0.1 and wants a token on every request for data. Requests with a foreign Host or Origin
  are refused.
- Workers start only in repositories that the user registered with `ob repo add`.
- A plan names a check such as `test`. Only the user defines what `test` runs, on the command line.
- Website clients use a second port with another token. They can chat and answer research tasks. They
  cannot start work, and do not learn about repositories or plans.
- Naming a worker in the chat starts it only when the user writes it on the dashboard.
- Text from workers and websites is shown as quoted data.
- Workers get no shell, and a worker that changes its worktree's `.git` file fails.
- A check runs code that workers wrote, with the user's rights. That is inherent, and the README says so.
- Nothing is ever pushed to a remote.

## Parts

| Module | Job |
| --- | --- |
| `store` | SQLite in WAL mode: repositories, plans, tasks, runs, messages, research, statistics |
| `plan` | Parse and validate a task graph, find file overlaps, order by longest chain |
| `sched` | Start ready tasks within the limits, driven by events; check and merge their work |
| `worker` | Start, resume, time out and kill worker processes; read their usage |
| `route` | Choose a worker from difficulty, failures, recent pass rate and load |
| `gate` | Trim output to error lines, build receipts |
| `git` | Worktrees, commits and merges |
| `proc` | Run a program with a time limit and stop its whole process tree |
| `find` | Search that returns whole definitions |
| `mcp` | The tools, over stdio and HTTP |
| `install` | Write the server entry into each app's configuration |
| `http` | The two ports, and `page.html` with the plans and the chat |
| `tunnel` | Run ngrok or cloudflared for the second port |

## Removed

Slack and other chat bots, R2 snapshots, issue trackers, sharing boards over git, wake manifests and the
connector proxy. None of them saves tokens or time.

## Restarts

Tasks that were running go back to the queue. A plan remembers the last commit of its branch that was
accepted, and drops whatever a stop between merge and check left behind it.

## Not measured

The Rust version was tested with a stand-in worker only. Tokens, cost and time of real plans have not been
compared with working without the board.
