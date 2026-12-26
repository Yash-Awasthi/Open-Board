# Approvals in Slack

When Claude Code or Codex asks whether it may run a shell command, the question can also come to
you as a Slack message with **Allow once**, **Deny** and **Answer in app**. This is off until you
write the file below. It has been tested against a simulated Slack only, so try it with harmless
commands first.

## What leaves this machine

The command in full, its folder and the name of the app go to a direct message in your own Slack
workspace, and stay there as long as the workspace keeps messages. Only commands run inside the
folders you list are sent. A command stays in the app when it

- is longer than 2,500 bytes, or holds control or invisible characters,
- looks like it contains a key or token,
- comes with settings that change how it runs, such as outside the sandbox.

## Set up

1. At <https://api.slack.com/apps> choose **Create New App**, **From a manifest**, and paste:

   ```yaml
   display_information:
     name: Open-Board approvals
   features:
     bot_user:
       display_name: Open-Board
   oauth_config:
     scopes:
       bot:
         - chat:write
         - im:write
   settings:
     interactivity:
       is_enabled: true
     socket_mode_enabled: true
   ```

2. Under **Basic Information**, **App-Level Tokens**, generate a token with the scope
   `connections:write`. It starts with `xapp-`.
3. Under **Install App**, install it and copy the bot token. It starts with `xoxb-`.
4. In your Slack profile menu, choose **Copy member ID**.
5. Write `slack.json` in the board directory, `~/.open-board` unless you chose another. Keep it
   readable by you alone: whoever has the tokens can post as the app.

   ```json
   {
     "app_token": "xapp-...",
     "bot_token": "xoxb-...",
     "user": "U0123456789",
     "projects": ["C:/work/my-project"],
     "hold_seconds": 120
   }
   ```

6. Run `ob slack check`, which sends you a test message, and restart the broker.
7. Run `ob install --client claude-code --hooks` or `ob install --client codex --hooks` again. Codex
   skips a changed hook until you trust it under `/hooks`.

## How it behaves

- Only a click by `user`, on the very message that asked, decides. The first click counts, and it
  is good for that one command.
- Claude Code shows its own prompt as well, and the first answer wins. Codex shows its prompt only
  once the question in Slack has ended, so press **Answer in app** to get it at once.
- After `hold_seconds` (10 to 300, default 120) the question goes back to the app. So it does when
  Slack is not reachable, the broker stops, or `slack.json` changes. Nothing is ever allowed by default.
- To turn it off, delete `slack.json`.

Any program running under your account can make the broker send you a question, but none can answer
one. `daemon.log` in the board directory notes how each question ended, without the command.
