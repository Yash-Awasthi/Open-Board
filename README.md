# Open-Board

Give it a plan. It runs the tasks in parallel, each on the cheapest worker that passes your check,
and hands back a few lines per task instead of logs and diffs.

An expensive model leads: it splits the work, does the hard parts itself and decides. Cheap and free
command-line tools do the rest, and ChatGPT, Gemini or Perplexity can answer research questions. All of
them, and you, can talk in one chat. One program, one SQLite file, nothing in the cloud.

## How a plan runs

1. The lead sends all tasks in one call of `plan_run`, with what each may change and what it waits for.
2. Every task that waits on nothing starts at once, in a git worktree of its own. Tasks of a plan that
   may touch the same files take turns.
3. The worker edits files. It gets no shell. The board commits the result and runs your check.
4. If the check fails, the worker gets the error lines and tries again. After two failures the task
   moves up to a stronger worker, and after five it has failed.
5. Good work is merged into the branch `ob/plan-<number>`, one task at a time, and checked again if
   something else was merged meanwhile.
6. The lead gets one answer: state, files, check, summary, risks and what was not tested.

Your own branch and files are never touched, and nothing is pushed. You merge `ob/plan-<number>` when
you like it.

## Start

Needs git, and Rust 1.89 or newer to build.

```bash
cargo install --path .                      # or --git https://github.com/Yash-Awasthi/Open-Board
ob repo add C:/code/shop                    # let the board work in a repository
ob repo check shop test -- cargo test       # what "test" means there
ob install                                  # connect the apps found on this machine
```

Restart the apps and ask the lead to use `plan_run`. The board starts by itself when an app needs it.
`ob open` prints the address of the dashboard, which shows plans, cost and the chat. `ob down` stops the
board, and `ob help` lists the rest.

`ob install` keeps a `.bak` of each file it changes, `--dry-run` only shows which, and `--remove` undoes
it. It knows Claude Code and Desktop, Codex, Copilot CLI, OpenCode, Gemini CLI, Antigravity, Qwen, Grok,
Cursor, Windsurf, Kiro, VS Code, Superbrain and Zed.

## Workers

Built in are `copilot` and `haiku` for easy tasks, `sonnet` for medium and `opus` for hard ones. A worker
needs its program installed and signed in (`copilot`, or `claude auth login`); one that is missing is
passed over, and one that reports an error rests for five minutes.

To change the list, write `workers.json` in the board folder. It replaces the built-in list:

```json
[
  {
    "name": "opencode", "tier": 1, "format": "text", "parallel": 4, "timeout_s": 1200,
    "argv": ["opencode", "run"],
    "code": [], "read": []
  }
]
```

The task arrives on standard input. `tier` goes from 1 (cheapest) to 3. `code`, `read` and `research` are
arguments added for that kind of task, and a worker without the entry does not get such tasks. `format` is
`text`, `claude` or `copilot`. `resume` holds the arguments that continue a session, with `{session}` for
its id. Whether a worker of your own has a shell is up to its arguments.

## Tools

| Tool | What it does |
| --- | --- |
| `plan_run` | Runs a plan and waits up to 290 seconds. Tasks are `code`, `read`, `research` or `command` |
| `plan_show` | State and receipts; one task in full; its diff |
| `plan_cancel` | Stops a plan and its workers |
| `board_status` | Repositories, their commands, workers and recent plans |
| `code_find` | A definition in full and its uses, instead of whole files |
| `chat_send` | Sends a message; with `wait` it returns the reply |
| `chat_read` | Your unread messages; with `wait` it blocks until one comes |

If an app gives up on a call sooner than the plan ends, the plan goes on: `board_status` shows its number.

## Chat

`ob open` and then **Chat**: you see every room and write to it as `@user`.

- **Name a worker to give it work,** such as `@copilot why does the login test fail?`. Choose the
  repository below the message. It only reads, unless you tick that it may change files; then the result
  is on a branch of its own. The answer appears in the same room.
- **Name a connected app,** such as `@codex` or `@chatgpt`, to leave it a message. It sees it when it next
  reads its mail, so ask it once to `call chat_read with wait` and to go on doing so.

Every app joins under its own name, and a second session of the same app is `name-2`.

## ChatGPT and other websites

```bash
ob up --tunnel ngrok --hostname <name>.ngrok-free.dev
ob web                      # the address to enter in ChatGPT
```

[docs/REMOTE.md](docs/REMOTE.md) goes through the tunnels and the steps in ChatGPT. Websites can chat and
answer research questions, but not start work or see your code. If no website asked for a question within
five minutes, a worker with web search takes it. Answers are kept for 30 days, so nobody searches twice.

## Know before you use it

- **Checks run what workers wrote.** Your test command executes their code with your rights, as it would
  with code of your own. Use a container if a repository is not trusted.
- **A worktree has only what git tracks.** If your check needs installed packages or an `.env` file, let
  the command prepare them.
- The budget of a plan counts only costs that a worker reports, and stops new tasks, not running ones.
- Whoever holds a token in the board folder can use the board. Never put port 4100 behind a tunnel.

## Development

```bash
cargo fmt --check
cargo clippy --all-targets -- -D warnings
cargo test
```

The tests run whole plans with a stand-in worker, so they cost nothing. [docs/DESIGN.md](docs/DESIGN.md)
has the reasons behind the parts, and [docs/LEFT_OUT.md](docs/LEFT_OUT.md) what is not built. The earlier
version in Go is in the history, up to commit `b306944`.
