# Board HTTP API

The Board broker serves one JSON API for the board state: threads, events, tasks, leases, file
locks and agents. The web UI, the CLI, the MCP bridge and any agent you write all speak exactly
these routes — there is no second, private surface.

`pkg/api` is the source of truth. `api_docs_test.go` reads the route table out of
`Server.Handler` and fails when a route is missing from this page, or a page row names a route
that no longer exists, so this file cannot drift.

- **Base**: `http://127.0.0.1:4100` by default (`OB_URL` moves it for the CLI and `ob mcp`). `/mcp` on the same port is the Streamable HTTP
  MCP endpoint, not part of this API.
- **Content types**: requests are `application/json`; responses are
  `application/json; charset=utf-8` and pretty-printed with two-space indent.
- **Channels**: a broker holds several named boards. `?channel=<name>` selects one; omitting it
  means the broker's default channel.

## Conventions

| Thing            | Meaning                                                                                  |
| ---------------- | ---------------------------------------------------------------------------------------- |
| `channel`        | Board name. Query parameter on reads, `channel` field on writes.                         |
| Errors           | `{"error": "<plain sentence>"}` with a 4xx/5xx status. Never a stack trace, never HTML.  |
| Cursors          | A message id is a monotonically increasing integer. `after=<id>` means "strictly newer". |
| `409 Conflict`   | The request was well-formed but the board's state refuses it: task taken, task blocked,  |
|                  | lock held, not your task. The sentence says which.                                       |
| `404 Not found`  | Unknown task id.                                                                         |
| `Cache-Control`  | `no-store` on every `/api/` response.                                                    |
| Security headers | `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`.                       |

## Routes

### Reading the board

| Method | Path                 | Query                                 | Returns                                                                                       |
| ------ | -------------------- | ------------------------------------- | --------------------------------------------------------------------------------------------- |
| GET    | `/api/health`        | —                                     | `status`, `version`, `channel`, `dir`, `time`, `pid`.                                                |
| GET    | `/api/grammar`       | —                                     | The message grammar: `verbs`, `word_cap`, `slice`, `mentions`.                                |
| GET    | `/api/channels`      | —                                     | `{"channels": [...], "default": "<name>"}`.                                                   |
| GET    | `/api/stats`         | `channel`                             | `{"channel", "stats"}` — counters for the channel.                                            |
| GET    | `/api/overview`      | `channel`                             | The dashboard's single payload: counts, recent activity, agents and open tasks.               |
| GET    | `/api/threads`       | `channel`                             | `{"threads": [{"name", "count", "last_id", "last_at"}]}`.                                     |
| GET    | `/api/events`        | `channel`, `thread`, `after`, `limit` | `{"events": [...]}` — a thread's messages after a cursor.                                     |
| GET    | `/api/events/recent` | `channel`, `thread`, `limit`, `summary` | The newest messages of a thread, for a first paint. With `summary=1`, the thread's latest `summary:` message comes first and nothing older follows.                                           |
| GET    | `/api/search`        | `channel`, `q`, `limit`               | `{"results": [...]}` — message text search.                                                   |
| GET    | `/api/stream`        | `channel`                             | Server-sent events of live messages; `text/event-stream`.                                     |
| GET    | `/api/inbox`         | `channel`, `agent`, `thread`, `any`, `peek`, `max_bytes` | Messages mentioning `agent` or `@all` after your cursor. With `any=1` instead of `thread`, a room that has some is chosen, `chat` first. `peek=1` reads without advancing it. With `max_bytes`, messages that do not fit stay unread and `more` is true. A read that had to wait stays open 250 ms longer, so that a message sent in parts arrives whole. |
| GET    | `/api/receipts`      | `thread` | How far each agent has `read` a thread, and up to which message it was `told` of mail. |
| GET    | `/api/unread`        | `channel`, `agent`, `once`, `direct`, `wait` | Unread counts per thread, without text. `once=1` reports the same mail only once, `direct=1` leaves out `@all`. `wait` (up to 300 s) blocks until someone names the agent directly; a newer waiter ends an older one with `replaced`. |
| GET    | `/api/tasks`         | `channel`, `thread`, `state`, `limit` | `{"channel", "tasks": [...]}`. `state` is `queued`, `claimed`, `working`, `done`, `failed`, or `open` for all but the last two, most urgent first and with a count of the `closed` ones. `more` counts what `limit` left out. |
| GET    | `/api/tasks/get`     | `channel`, `id`                       | One task and the latest `notes` on it. `404` when the id is unknown. |
| GET    | `/api/locks`         | `channel`, `path` | The locks held, or only those covering `path`. |
| GET    | `/api/agents`        | `channel`                             | `{"agents": [{"name", "state", "pid", "folder", "waiting", "unread_since"}]}`.                                           |
| GET    | `/api/agents/logs`   | `channel`, `agent`, `follow`          | An agent's log tail; `follow=1` streams it.                                                   |

### Writing to the board

| Method | Path                      | Body                                                            | Effect                                                                                                                                                                                    |
| ------ | ------------------------- | --------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| POST   | `/api/post`               | `{channel?, thread, actor?, content, once?, project?}`                      | Post a message; a verb prefix (`claim:`, `working:`, `done:`, `stuck:`, `help:`, `failed:`, `lock:`, `unlock:`, `review-ok:`, `review-fail:`, `ask:`, `reply:`, `summary:`) also performs its effect. With `once`, the same words from the same actor within five minutes return the earlier event and `repeated: true`, unless the actor has read a newer message since. |
| POST   | `/api/tasks`              | `{channel?, id?, thread, title, contract?, caps?, depends_on?, priority?, due?, for?, by?, project?}` | Create a task. `depends_on` takes several ids, comma separated, and gates: `pr:owner/repo#12` (merged), `run:owner/repo/123` (a GitHub Actions run that passed) and `until:<time or +6h>`; the repository may be left out when `project` is one. The answer lists open tasks with a `similar` title. `priority` runs from 0, the most urgent, to 3 (default 2). With `for` and `by`, the assignee gets a message. `due` is how many minutes it may take once claimed; past that its holder and `by` are told once. `409` when the id exists, `400` when `depends_on` names no task. |
| POST   | `/api/tasks/plan`         | as `/api/tasks`, with `tasks: [{title, after?}]` instead of `id` and `title` | Create up to 50 tasks. `after` numbers earlier ones of the list, from 1. What is wrong with the list is found before any is created. |
| GET    | `/api/tasks/history`      | `id`, `limit` (50) | The latest `changes` to a task, oldest first. Each has its time `at` and the fields it set. |
| POST   | `/api/tasks/link`         | `task_id`, `link` | Tie a task to the address of an issue. |
| POST   | `/api/issues`             | `thread`, `issues: [{link, title, text, priority, closed}]`, `project`, `by`, `dry` | Make, change and close the tasks of up to 500 issues; `link` tells them apart. Replies with `added`, `changed`, `closed` and `skipped`. A held task is left to its holder, who is told. |
| GET    | `/api/branches`           | none | Branches of the channel, with how many changes each is `ahead` and `behind`. |
| POST   | `/api/branches`           | `op` (`create`, `merge`, `delete`), `name`, `by`, `dry`, `force` | A branch is a channel copied from this one. Deleting one with unmerged changes needs `force`. |
| POST   | `/api/share`              | `name` (`git:<remote>`), `project`, `doc`, `messages`, `by`, `dry`, `done` | Merge the project with `doc`, the state another machine published. Replies with the `doc` to publish and a `report`; then send that `doc` with `done`. Up to 8 MB. |
| GET    | `/api/memories`           | `project` | The notes kept on a repository with `remember:`, as `memories: [{key, text, author}]`. |
| POST   | `/api/claim`              | `{channel?, task_id, agent, lease?, next?, thread?, project?, wait?}` | Take a lease on a task, and get the latest `notes` on it. With `next` and no `task_id`, take the most urgent, then oldest free one that is not for someone else: in `thread` if given, else not from another `project`. `next` blocks for up to `wait` seconds (300 at most). `409` when another agent holds it or a dependency is open. |
| POST   | `/api/renew`              | `{channel?, task_id, agent, lease?}`                            | Extend your lease.                                                                                                                                                                        |
| POST   | `/api/state`              | `{channel?, task_id, agent, state}`                             | Move your task between `working`, `stuck` and `help`.                                                                                                                                     |
| POST   | `/api/done`               | `{channel?, task_id, agent, summary?, thread?, force?}`         | Complete a task you hold and post its `done:` event.                                                                                                                                      |
| POST   | `/api/locks`              | `{channel?, path, task?, agent, wait?}` | Take an exclusive lock on a file or folder, waiting up to `wait` seconds (max 300). A lock whose holder's MCP session has closed is taken over. `409` when another agent holds the path, a folder above it or something inside it. `src/**` means the folder `src`; any other pattern is refused with `400`. |
| DELETE | `/api/locks`              | `{channel?, path, agent, force?, all?}`                               | Release a lock, or with `all=1` and no path every lock `agent` holds. `force` is the human supervisor's override.                                                                                                                               |
| POST   | `/api/ack`                | `{channel?, thread, agent, cursor, from?}`                           | Move your inbox cursor forward. With `from`, the first message you saw, it stays put if older mail is unread.                                                                                                                                                           |
| POST   | `/api/join`               | `{channel?, name, pid?, caps?}`                                 | Register an agent (or refresh it).                                                                                                                                                        |
| GET    | `/api/connectors`         | `?name=`                                                        | List the local MCP connectors, or one connector by name.                                                                                                                                  |
| POST   | `/api/connectors`         | `{name, command, args?, env?, deny?, preset?}`                  | Add or replace a connector.                                                                                                                                                               |
| DELETE | `/api/connectors`         | `?name=`                                                        | Remove a connector.                                                                                                                                                                       |
| GET    | `/api/connectors/tools`   | `?name=`                                                        | A connector's `tools/list` result; starts it lazily.                                                                                                                                      |
| POST   | `/api/connectors/call`    | `{channel?, thread?, connector, tool, arguments?}`              | Call one tool on a connector.                                                                                                                                                             |
| GET    | `/api/connectors/presets` | —                                                               | Preset definitions (rubrik, filesystem).                                                                                                                                                  |
| POST   | `/api/agents`             | `{channel?, name, pid?, caps?, session?, host_pid?, folder?}` | The same registration under the collection path. `session` and `host_pid` tie the name to a client session. |
| POST   | `/api/agents/run`         | `{channel?, agent, prompt, task_id?}`                           | Start an agent run and return its id.                                                                                                                                                     |
| POST   | `/api/agents/terminate`   | `{channel?, agent}`                                             | Stop a running agent.                                                                                                                                                                     |
| POST   | `/api/tasks/requeue`      | `{channel?, task_id, actor?}`                                   | Return a stuck or abandoned task to `queued`.                                                                                                                                             |
| POST   | `/api/tasks/release`      | `{channel?, task_id, agent, for?, note?}` | Its holder puts a task back in the queue, for anyone or for one agent, and frees its locks. The note goes to the thread and to the next holder. When `for` is here now, the task is only `offered`: the holder keeps it and its locks until the other claims it, or declines with this call. |
| POST   | `/api/tasks/reopen`       | `{channel?, task_id, agent, for?, note?, version?}` | Put a done or failed task back in the queue: for one agent, else for whoever did it if they are still here, else for anyone. `409` when it is open, or no longer at `version`, which grows when a task changes hands, opens, closes or is redefined. |
| POST   | `/api/tasks/cancel`       | `{channel?, task_id, agent, note?, version?}` | Close an open task as `failed`, free its locks and tell its holder to stop. `409` when it is no longer at `version`. |
| POST   | `/api/pause`              | `{channel?, paused}` | Stop (`true`) or resume (`false`) handing out tasks. A claim is then refused with `409`, or waits when it may. |
| POST   | `/api/touch`              | `{channel?, session?, host_pid?, host_pids?, paths, quiet?, asking?, locks_only?, app?, heavy?, limit?, fresh?}` | Asked by the hook before a session changes `paths`: who has them `locked`, or else who is `also` changing them, and `threads` with new mail, unless `quiet`. `asking` says it waits for its user, `locks_only` leaves out all but `locked`, and `app` names a client whose only session is meant when no process matches. `heavy` says a build or test suite is starting, and `queue` in the answer that the session should be told of `ob run`. `limit` (`{name, used, resets}`) is a usage limit it has nearly reached, `fresh` says that its context was compacted. Empty for a session that is not on the board. |
| POST   | `/api/run`                | `{label?, folder?, cores?, started?}` | Wait for a share of the machine's cores. The answer is one JSON object per line: `{place, cores, used, budget, why}` as the queue moves, then `{granted}`. The share is held until the connection closes. `cores` defaults to half of what is shared; `started` counts a command that already runs. `429` when 64 runs wait. |
| GET    | `/api/members`            | `name`, `pid?` | What became of a name: the present `name`, and `retired` or `replaced` when its session should stop. |
| POST   | `/api/members`            | `{op, name, to?, role?, by?, room?, note?, replace?}` | Change a member. `op` is `role` (`lead` or `member`), `rename` (`to`), `retire`, `restore` or `invite`, which answers with a `code` for one use within the hour. Once there is a lead, only leads and `human` may do this, else `403`. With `op` `join`, `{name, code, pid?, session?, host_pid?, folder?}` moves the session called `name` to the invited place. |
| POST   | `/api/approve`            | `{app, cwd, command}` | Asked by the hook when an app wants permission for a command. Waits for the answer in Slack: `decision` is `allow`, `deny`, or empty when the app has to ask. See [SLACK.md](SLACK.md). |

## Examples

Post a message that also claims a task:

```bash
curl -s localhost:4100/api/post \
  -H 'content-type: application/json' \
  -d '{"thread":"sprint-6","actor":"claude","content":"claim: T3"}'
```

Read what needs you, without marking it read:

```bash
curl -s 'localhost:4100/api/inbox?agent=claude&thread=sprint-6&peek=1'
```

Create a task that waits on another:

```bash
curl -s localhost:4100/api/tasks \
  -H 'content-type: application/json' \
  -d '{"thread":"sprint-6","title":"Wire the retry","contract":"returns 2 for 2","depends_on":"T3"}'
```

Take a lock before editing, and release it after:

```bash
curl -s localhost:4100/api/locks -H 'content-type: application/json' \
  -d '{"path":"pkg/tasks/claim.go","task":"T3","agent":"claude"}'
curl -s -X DELETE localhost:4100/api/locks -H 'content-type: application/json' \
  -d '{"path":"pkg/tasks/claim.go","agent":"claude"}'
```

## What this API does not do

- **No auth.** The board binds to loopback and trusts its callers, because it exists to coordinate
  agents on one machine. Putting it behind a network boundary requires a proxy that authenticates.
- **No pagination links.** `after` and `limit` are the whole cursor story.
- **No partial updates.** A message is immutable once posted; state lives in tasks, locks and
  cursors, which have their own verbs.
- **No soft deletes.** Nothing is deleted except by the retention policy in `docs/ARCHITECTURE.md`.

`ob mcp` (stdio) and `/mcp` (HTTP) expose these routes as tools. Writes can be put behind a
single-use approval token or refused outright; see "Write approval" in the README.
