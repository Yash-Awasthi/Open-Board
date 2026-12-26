# Installing Open-Board for the user

Run the commands from the folder that holds `Cargo.toml`. Ask the user wherever it says **ASK**, and show
the exact error if a step fails twice. Never print or commit a token.

1. `cargo --version` must show 1.89 or newer, and `git --version` must work. If not, **ASK** before you
   install anything.
2. `cargo install --path .`, then `ob --version`. Expect `ob 2.0.0`.
3. **ASK** which repositories the board may work in. For each: `ob repo add <path>`.
4. **ASK** which command proves that the code of a repository works. Then
   `ob repo check <repo> test -- <command>`. Try the command yourself first.
5. `ob install --dry-run` lists the files that would change. **ASK** before you run `ob install`.
6. `ob up`. Expect `running on port 4100`. If the port is in use, set `OB_PORT` for the user's account and
   try again.
7. Tell the user to quit and reopen the apps, and that easy tasks need `copilot` or `claude` signed in.

Do not open a tunnel unless the user asks for one. `docs/REMOTE.md` has the steps. Only the second port
may be public, never port 4100.

To undo it: `ob install --remove`, `ob down`, `cargo uninstall open-board`. The folder `~/.open-board`
holds the plans; **ASK** before you delete it.
