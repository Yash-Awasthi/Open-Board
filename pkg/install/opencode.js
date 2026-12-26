// Written by ob install; ob install --client opencode --hooks --remove deletes it.
// Asks "%PATH%" hook opencode <event> before a file changes, and wakes an idle
// session when someone on the board writes to it.
import { spawn } from "node:child_process"
import { existsSync } from "node:fs"

const program = %PROGRAM%
const args = %ARGS%
const changes = /^(edit|write|multiedit|patch|apply_patch|bash|shell)$/

// ask never fails: without an answer the session carries on.
function ask(event, input, timeout) {
  let child
  const answer = new Promise((resolve) => {
    if (!existsSync(program)) return resolve({})
    let out = ""
    child = spawn(program, ["hook", "opencode", event, ...args], { stdio: ["pipe", "pipe", "ignore"], windowsHide: true, timeout })
    child.stdout.on("data", (data) => (out += data))
    child.stdin.on("error", () => {})
    child.on("error", () => resolve({}))
    child.on("close", () => {
      try {
        resolve(JSON.parse(out) ?? {})
      } catch {
        resolve({})
      }
    })
    child.stdin.end(JSON.stringify(input))
  })
  return { answer, stop: () => child?.kill() }
}

function board(directory, isSubagent, prompt) {
  let waiting
  const stop = () => {
    waiting?.stop()
    waiting = undefined
  }
  const call = (event, session, tool, input) =>
    ask(event, { session_id: session, cwd: directory, tool_name: tool, tool_input: input }, 5000).answer
  return {
    stop,
    async before(session, tool, input) {
      stop() // a working session hears of mail with its next change
      if (!changes.test(tool)) return
      const { refuse } = await call("PreToolUse", session, tool, input)
      if (refuse) throw new Error(refuse)
    },
    async after(session, tool, input) {
      return changes.test(tool) ? (await call("PostToolUse", session, tool, input)).news : undefined
    },
    async idle(session) {
      if (await isSubagent(session)) return
      stop()
      const mine = (waiting = ask("Wait", { session_id: session, cwd: directory }))
      const { mail } = await mine.answer
      if (!mail || waiting !== mine) return
      waiting = undefined
      await prompt(session, mail)
    },
  }
}

const quietly = (promise) => promise.catch((error) => console.error("open-board:", error?.message ?? error))

export default {
  id: "open-board",

  // OpenCode 2
  async setup(ctx) {
    const here = board(
      ctx.location.directory,
      async (sessionID) => Boolean((await ctx.session.get({ sessionID }))?.parentID),
      (sessionID, text) => ctx.session.prompt({ sessionID, text }),
    )
    await ctx.tool.hook("execute.before", (event) => here.before(event.sessionID, event.tool, event.input))
    await ctx.tool.hook("execute.after", async (event) => {
      const news = await here.after(event.sessionID, event.tool, event.input)
      if (news && event.status === "completed" && typeof event.result?.content === "string") {
        event.result = { ...event.result, content: event.result.content + "\n\n" + news }
      }
    })
    const events = new AbortController()
    quietly(
      (async () => {
        for await (const event of ctx.event.subscribe({ types: ["session.idle"], signal: events.signal })) {
          quietly(here.idle(event.data.sessionID))
        }
      })(),
    )
    return () => {
      events.abort()
      here.stop()
    }
  },

  // OpenCode 1
  async server({ client, directory }) {
    const here = board(
      directory,
      async (id) => Boolean((await client.session.get({ path: { id } })).data?.parentID),
      (id, text) => client.session.promptAsync({ path: { id }, body: { parts: [{ type: "text", text }] } }),
    )
    return {
      "tool.execute.before": (input, output) => here.before(input.sessionID, input.tool, output.args),
      "tool.execute.after": async (input, output) => {
        const news = await here.after(input.sessionID, input.tool, input.args)
        if (news) output.output += "\n\n" + news
      },
      event: async ({ event }) => {
        if (event.type === "session.idle") quietly(here.idle(event.properties.sessionID))
      },
      dispose: async () => here.stop(),
    }
  },
}
