// ACR hook runtime for OpenCode plugins (OpenCode 1.x plugin API).
//
// Each generated .opencode/plugins/acr____*.js file calls hook() with one
// package hook. hook() returns the OpenCode plugin that runs that hook as a
// command with the same contract every other ACR adapter gives it: one Claude
// Code style JSON object on stdin, CLAUDE_PROJECT_DIR in the environment, exit
// 0 to accept, exit 2 to block, and the portable JSON reply fields on stdout.
import { spawn } from "node:child_process"
import path from "node:path"
import { fileURLToPath } from "node:url"

// <project>/.opencode/hooks/acr-hook.js
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..")

const NAMES = {
  "session-start": "SessionStart",
  "user-prompt-submit": "UserPromptSubmit",
  "pre-tool-use": "PreToolUse",
  "post-tool-use": "PostToolUse",
  stop: "Stop",
}
const ACTIONS = {
  "session-start": "provided session feedback",
  "user-prompt-submit": "blocked the prompt",
  "pre-tool-use": "denied the tool call",
  "post-tool-use": "provided feedback after the tool call",
  stop: "requested continuation",
}
const GATES = new Set(["pre-tool-use", "user-prompt-submit"])

// Keep hook text from smuggling terminal or bidi control characters.
function clean(text) {
  const bounded = text.length > 16384 ? text.slice(0, 16384) + "\n[hook detail truncated]" : text
  return bounded
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f\u202a-\u202e]/g, (c) => "\\u" + c.charCodeAt(0).toString(16).toUpperCase().padStart(4, "0"))
    .trim()
}

function describe(spec, detail, failure) {
  const prefix = `ACR hook ${spec.path} (${spec.event}): `
  if (failure) return `${prefix}runtime failure: ${clean(detail)}; fix the hook and run acr realize before retrying.`
  const text = clean(detail)
  return text ? `${prefix}${ACTIONS[spec.event]}: ${text}` : `${prefix}${ACTIONS[spec.event]} without providing a reason.`
}

// run executes the hook and resolves with its exit status and output, or with
// a failure string when it cannot start or overruns its deadline.
function run(spec, directory, input) {
  return new Promise((resolve) => {
    const stdout = []
    const stderr = []
    let finished = false
    let timer
    const finish = (result) => {
      if (finished) return
      finished = true
      clearTimeout(timer)
      resolve(result)
    }
    let child
    try {
      child = spawn(path.join(root, spec.path), spec.args, {
        cwd: directory,
        env: { ...process.env, CLAUDE_PROJECT_DIR: root },
        stdio: ["pipe", "pipe", "pipe"],
      })
    } catch (error) {
      return finish({ failure: `cannot run hook (${error.code || error.name})` })
    }
    child.on("error", (error) => finish({ failure: `cannot run hook (${error.code || error.name})` }))
    child.stdout.on("data", (chunk) => stdout.push(chunk))
    child.stderr.on("data", (chunk) => stderr.push(chunk))
    child.stdin.on("error", () => {})
    child.on("close", (code, signal) =>
      finish({ code, signal, stdout: Buffer.concat(stdout).toString("utf8"), stderr: Buffer.concat(stderr).toString("utf8") }),
    )
    timer = setTimeout(() => {
      finish({ failure: "timed out" })
      child.kill("SIGTERM")
      setTimeout(() => child.kill("SIGKILL"), 200)
    }, spec.timeout * 1000)
    child.stdin.end(JSON.stringify(input))
  })
}

function isObject(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

// interpret maps a finished run onto { block, detail, context, input } or
// { failure }. block means the hook intentionally denied or blocked.
function interpret(spec, result) {
  if (result.failure) return { failure: result.failure }
  if (result.code === 2) return { block: true, detail: result.stderr }
  if (result.code !== 0) return { failure: `exited ${result.code ?? result.signal}; stdout discarded` }
  const text = result.stdout.trim()
  if (!text.startsWith("{")) {
    // Plain text is context for the two events that accept it.
    return { context: spec.event === "session-start" || spec.event === "user-prompt-submit" ? text : "" }
  }
  let value
  try {
    value = JSON.parse(text)
  } catch {
    return { failure: "printed invalid JSON" }
  }
  const specific = value.hookSpecificOutput ?? {}
  if (!isObject(specific)) return { failure: "hookSpecificOutput must be an object" }
  for (const [name, field] of [
    ["additionalContext", specific.additionalContext],
    ["permissionDecision", specific.permissionDecision],
    ["permissionDecisionReason", specific.permissionDecisionReason],
    ["decision", value.decision],
    ["reason", value.reason],
  ]) {
    if (field !== undefined && typeof field !== "string") return { failure: `${name} must be a string` }
  }
  if (!["allow", "deny", "ask", "defer", undefined].includes(specific.permissionDecision)) {
    return { failure: "invalid permissionDecision" }
  }
  if (!["block", "approve", undefined].includes(value.decision)) return { failure: "invalid decision" }
  const reply = { context: specific.additionalContext ?? "" }
  const denied = spec.event === "pre-tool-use" && (specific.permissionDecision === "deny" || specific.permissionDecision === "ask")
  if (denied || value.decision === "block" || (GATES.has(spec.event) && value.continue === false)) {
    reply.block = true
    reply.detail = (denied && specific.permissionDecisionReason) || value.reason || specific.permissionDecisionReason || ""
    if (specific.permissionDecision === "ask") {
      reply.detail += `${reply.detail ? "\n" : ""}OpenCode cannot ask for confirmation here; ask the user in the conversation and retry if they approve.`
    }
  } else if (spec.event === "pre-tool-use" && specific.permissionDecision === "allow" && isObject(specific.updatedInput)) {
    reply.input = specific.updatedInput
  }
  return reply
}

// hook returns the OpenCode plugin for one package hook:
//   id      the package hook ID, for diagnostics
//   event   the ACR hook event
//   path    the realized executable, relative to the project root
//   args    arguments from the manifest
//   tool    native tool ID a pre-tool-use hook is limited to, or ""
//   timeout seconds before the hook is stopped
export function hook(spec) {
  return async ({ client, directory }) => {
    const name = `acr-hook:${spec.id}`
    const notify = (message, level = "warn") => {
      // The log is always there; the toast only exists with a TUI.
      client.app.log({ body: { service: name, level, message } }).catch(() => {})
      client.tui.showToast({ body: { message, variant: level === "error" ? "error" : "warning" } }).catch(() => {})
    }
    const invoke = async (sessionID, fields) => {
      const input = { hook_event_name: NAMES[spec.event], session_id: sessionID, transcript_path: null, cwd: directory, ...fields }
      const reply = interpret(spec, await run(spec, directory, input))
      if (!reply.failure) return reply
      const message = describe(spec, reply.failure, true)
      // A gate that cannot run must not wave the action through.
      if (GATES.has(spec.event)) {
        notify(message, "error")
        throw new Error(message)
      }
      notify(message)
      return {}
    }
    // Subagent sessions run their own tools but are not session boundaries.
    const roots = new Map()
    const isRoot = (id) => {
      if (!roots.has(id)) {
        roots.set(
          id,
          client.session.get({ path: { id } }).then(
            (response) => !response.data?.parentID,
            () => true,
          ),
        )
      }
      return roots.get(id)
    }
    const contexts = new Map()
    const addContext = (output, sessionID) => {
      const context = contexts.get(sessionID)
      if (context) output.system.push(context)
    }

    switch (spec.event) {
      case "pre-tool-use":
        return {
          "tool.execute.before": async (input, output) => {
            if (spec.tool && input.tool !== spec.tool) return
            const reply = await invoke(input.sessionID, { tool_name: input.tool, tool_input: output.args, tool_use_id: input.callID })
            if (reply.block) throw new Error(describe(spec, reply.detail))
            if (reply.input) {
              for (const key of Object.keys(output.args)) delete output.args[key]
              Object.assign(output.args, reply.input)
            }
          },
        }
      case "post-tool-use":
        return {
          "tool.execute.after": async (input, output) => {
            const reply = await invoke(input.sessionID, {
              tool_name: input.tool,
              tool_input: input.args,
              tool_use_id: input.callID,
              tool_response: { title: output.title, output: output.output, metadata: output.metadata },
            })
            const feedback = reply.block ? describe(spec, reply.detail) : reply.context
            if (feedback) output.output = `${output.output}\n\n${feedback}`
          },
        }
      case "user-prompt-submit":
        return {
          "chat.message": async (input, output) => {
            if (!(await isRoot(input.sessionID))) return
            const prompt = output.parts.filter((part) => part.type === "text").map((part) => part.text).join("\n")
            const reply = await invoke(input.sessionID, { prompt })
            if (reply.block) {
              const message = describe(spec, reply.detail)
              notify(message, "error")
              throw new Error(message)
            }
            // The context rides along with the turn this prompt starts.
            contexts.set(input.sessionID, reply.context ?? "")
          },
          "experimental.chat.system.transform": async (input, output) => addContext(output, input.sessionID),
        }
      case "session-start": {
        const started = new Map()
        const start = (sessionID, source) => {
          if (!started.has(sessionID)) {
            started.set(
              sessionID,
              (async () => {
                if (!(await isRoot(sessionID))) return
                const reply = await invoke(sessionID, { source })
                if (reply.block) notify(describe(spec, reply.detail))
                else if (reply.context) contexts.set(sessionID, reply.context)
              })(),
            )
          }
          return started.get(sessionID)
        }
        return {
          event: async ({ event }) => {
            if (event.type !== "session.created") return
            const info = event.properties.info
            roots.set(info.id, Promise.resolve(!info.parentID))
            await start(info.id, "startup")
          },
          // Sessions this process did not create were resumed.
          "experimental.chat.system.transform": async (input, output) => {
            if (!input.sessionID) return
            await start(input.sessionID, "resume")
            addContext(output, input.sessionID)
          },
        }
      }
      case "stop":
        return {
          event: async ({ event }) => {
            if (event.type !== "session.idle") return
            const sessionID = event.properties.sessionID
            if (!(await isRoot(sessionID))) return
            // A session that goes idle has ended its turn; the turn cannot be continued from here.
            const reply = await invoke(sessionID, { stop_hook_active: false })
            if (reply.block) notify(describe(spec, reply.detail))
          },
        }
    }
    return {}
  }
}
