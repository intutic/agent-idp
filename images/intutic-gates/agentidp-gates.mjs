// agentidp-gates: Intutic's tool-call gates for one sandbox, standalone (GuardrailPolicy
// spec.intutic.toolGates, docs/guides/intutic.md), the sandbox's sidecar. Everything that decides
// is Intutic's own code at the pinned version (@intutic/cli, @intutic/sync-daemon, @intutic/gate):
//
//   - the policy snapshot the gates read is compiled from the policy's SOPs, with their
//     review_before: and closed_lanes: holds that hold (writePolicySnapshot's 'hold' mode, as
//     `intutic connect` writes it), where `gates install` with no control plane refuses them;
//   - the SOPs' deny_tools: and hook_rule: become the snapshot's SOP rules, rendered as
//     Intutic's control plane renders them for the gates (renderToolPattern, renderArgPattern):
//     standalone, `gates install` leaves both to the proxy, which cannot see every agent's
//     model calls (a vendor-hosted model's, say);
//   - POST /check on localhost (INTUTIC_GATE_PORT) is Intutic's SDK gate (@intutic/gate's
//     Gate.guard) for the platform's tools: the harness shim asks it before each call
//     (arc_shim.intutic_gate) and answers {allowed} or {allowed: false, code, message};
//   - for a coding CLI, `intutic gates install` writes its hook gate (a script and the CLI's
//     hook config) into INTUTIC_GATES_DIR, which the harness container shares and links in;
//   - the hook gates' review requests and events are posted to the control plane, and the
//     approvals it answers cached where they read them.
//
// The control plane is the agent's guardian (INTUTIC_CONTROL_PLANE_URL): it serves the routes of
// Intutic's published API the gates call (holds, approved bypasses, events) from the platform's
// ApprovalRequests and decision logs. Edited SOPs are compiled again within seconds.
//
// Environment:
//   INTUTIC_GATES_HOOKS        Intutic's id for the harness whose hook gate to install
//                              (claude-code, codex, …); empty for a framework, which only the
//                              SDK gate covers
//   INTUTIC_SOPS_DIR           the policy's SOPs (the ConfigMap's mount)
//   INTUTIC_GATES_DIR          the directory shared with the harness: ws/ is the gates'
//                              workspace, home/ their home (the snapshot and the approval cache)
//   INTUTIC_CONTROL_PLANE_URL  the guardian
//   INTUTIC_API_KEY            the token the gates send it
//   INTUTIC_GATE_PORT          the check endpoint's port (4102)
//   INTUTIC_GATE_BIND          the address it listens on (127.0.0.1: only the pod reaches it)
//   INTUTIC_GATE_HEALTH_PORT   GET /healthz alone, on every address (4103): the kubelet's
//                              readiness probe, which calls the pod's IP
import { spawnSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import fs from 'node:fs'
import http from 'node:http'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import {
  drainHookEvents,
  drainReviewRequests,
  loadLocalSopEntries,
  localDecideRules,
  localHoldTokensFor,
  localResolvedPolicy,
  writePolicySnapshot,
} from '@intutic/sync-daemon'
import { Gate, GateClient, IntuticGateRefusal } from '@intutic/gate'
import { parseFrontMatterEnforcing, renderArgPattern, renderToolPattern, splitFrontMatter } from '@intutic/shared-types'

const env = (name, fallback) => {
  const v = process.env[name] ?? fallback
  if (v === undefined) throw new Error(`agentidp-gates: ${name} is not set`)
  return v
}
const hookHarness = env('INTUTIC_GATES_HOOKS', '')
const sopsDir = env('INTUTIC_SOPS_DIR')
const dir = env('INTUTIC_GATES_DIR')
const controlPlane = env('INTUTIC_CONTROL_PLANE_URL').replace(/\/+$/, '')
const apiKey = env('INTUTIC_API_KEY')
const port = Number(env('INTUTIC_GATE_PORT', '4102'))
const bind = env('INTUTIC_GATE_BIND', '127.0.0.1')
const healthPort = Number(env('INTUTIC_GATE_HEALTH_PORT', '4103'))
const ws = path.join(dir, 'ws')
const home = path.join(dir, 'home')
const hooks = path.join(home, '.intutic', 'hooks')
// The hook scripts' events directory, which the harness writes too: a volume of its own, linked into
// the workspace, since a volume mounted inside this one would leave its parents to the runtime, as root.
const eventsDir = env('INTUTIC_GATES_EVENTS_DIR', '')
const harnesses = hookHarness ? [hookHarness] : []
// The SDK gate and the hook gates read the snapshot here.
process.env.INTUTIC_SNAPSHOT_RULES = path.join(hooks, 'policy-snapshot.rules')

// refreshApprovedBypasses is the sync daemon's, not in the package's exports: its module, at the
// pinned version, is loaded from where the package installed it.
const daemonDist = path.dirname(fileURLToPath(import.meta.resolve('@intutic/sync-daemon')))
const { refreshApprovedBypasses } = await import(path.join(daemonDist, 'lib', 'approvedBypasses.js'))
const intutic = path.join(path.dirname(fileURLToPath(import.meta.url)), 'node_modules', '.bin', 'intutic')

// The SOP files as the proxy reads them: directly in the directory and one folder down (a set).
// A ConfigMap volume's own ..data directories are dot-named and skipped.
function sopFiles() {
  const out = []
  const walk = (d, depth) => {
    let entries = []
    try { entries = fs.readdirSync(d, { withFileTypes: true }) } catch { return }
    for (const e of entries) {
      if (e.name.startsWith('.')) continue
      const p = path.join(d, e.name)
      if (e.name.endsWith('.md') && (e.isFile() || e.isSymbolicLink())) out.push(p)
      else if (depth === 0 && (e.isDirectory() || e.isSymbolicLink())) walk(p, 1)
    }
  }
  walk(sopsDir, 0)
  return out.sort()
}

function fingerprint() {
  const h = createHash('sha256')
  for (const f of sopFiles()) h.update(f).update('\0').update(fs.readFileSync(f)).update('\0')
  return h.digest('hex')
}

// The SDK gates, one per session (a gate keeps a session's state: its outcomes, its plan). Made
// anew after each compile, so they read the new snapshot.
let gates = new Map()
function gateFor(session) {
  let g = gates.get(session)
  if (!g) {
    if (gates.size >= 256) gates = new Map()
    g = new Gate({ useHookGate: false, useSopRules: false },
      new GateClient({ baseUrl: controlPlane, apiKey, sessionId: session, harness: 'agentidp' }))
    gates.set(session, g)
  }
  return g
}

// sopRules are the block rules the SOPs' deny_tools: and hook_rule: lines say, as the gates read
// them from a policy snapshot (ResolvedPolicy.sopRules): a tool-name pattern and, for a hook rule,
// an argument pattern. Like Intutic's own rule records, an SOP in mode: shadow, or scoped to
// roles:, compiles none: the gate knows no agent role, and a shadow rule only reports.
function sopRules(sops) {
  const rules = []
  for (const sop of sops) {
    const front = splitFrontMatter(sop.content).front
    const fm = parseFrontMatterEnforcing(front)
    if (fm.mode === 'shadow' || fm.roles.length > 0) continue
    for (const tool of fm.denyTools) {
      rules.push({ id: `deny_tools.${tool}`, toolPattern: renderToolPattern([tool]), action: 'block',
        reason: `Refused: ${tool} is declared in deny_tools: (${sop.sopId})` })
    }
    for (const line of front.split('\n')) {
      const value = line.trim().startsWith('hook_rule:') ? line.trim().slice('hook_rule:'.length).trim() : ''
      if (!value) continue
      let rule
      try { rule = JSON.parse(value) } catch {
        console.error(`agentidp-gates: ${sop.sopId}: a hook_rule: line that is not JSON is left to the proxy`)
        continue
      }
      if (!Array.isArray(rule.tools) || rule.tools.length === 0 || rule.roles?.length || rule.mode === 'shadow') continue
      const argPattern = renderArgPattern(rule.argContains ?? [], rule.argNotContains ?? [])
      rules.push({ id: String(rule.id || `hook_rule.${sop.sopId}`), toolPattern: renderToolPattern(rule.tools), action: 'block',
        reason: String(rule.reason || `Refused by a hook_rule: of ${sop.sopId}`), ...(argPattern ? { argPattern } : {}) })
    }
  }
  return rules
}

// Where a CLI whose hook gate `gates install` writes only in the workspace finds the same file in
// its home: the harness shim links the gates' home into the CLI's (arc_shim.link_intutic_hooks),
// never into the agent's workspace, which is the user's.
const workspaceHooks = {
  opencode: [['.opencode/plugins', '.config/opencode/plugins']],
  openhands: [['.openhands/hooks.json', '.openhands/hooks.json']],
  // Cline's CLI searches ~/.cline/hooks among its user-level hook directories (sdk/packages/shared
  // storage/paths.ts, resolveHooksConfigSearchPaths).
  cline: [['.clinerules/hooks', '.cline/hooks']],
}

function promoteWorkspaceHooks() {
  for (const [from, to] of workspaceHooks[hookHarness] ?? []) {
    const src = path.join(ws, from)
    if (fs.existsSync(src)) fs.cpSync(src, path.join(home, to), { recursive: true })
  }
  if (hookHarness === 'openclaw') homeOpenclawPlugin()
  if (hookHarness === 'antigravity') antigravityAllowDecision()
}

// Antigravity's CLI (1.4.7) reads a hook's empty decision ({}) as a denial, and Intutic's gate prints
// {} for a call it allows (as Antigravity's desktop app reads it, no decision): every call would be
// refused. The gate's script is renamed, and a wrapper takes its place, which answers
// {"decision":"allow"} for it; a refusal, an error or no answer passes through as the gate gave
// it. The hook config is left as Intutic wrote it, so a CLI home it is merged into never holds an
// entry of each.
const WRAPPER_MARK = 'agentidp-gates: Antigravity allow wrapper'

function antigravityAllowDecision() {
  const hooksDir = path.join(ws, '.intutic', 'hooks')
  const script = path.join(hooksDir, 'antigravity-cli-check.js')
  const gate = path.join(hooksDir, 'antigravity-cli-check.intutic.js')
  if (!fs.existsSync(script) || fs.readFileSync(script, 'utf8').includes(WRAPPER_MARK)) return
  fs.rmSync(gate, { force: true })
  fs.renameSync(script, gate)
  fs.writeFileSync(script, `#!/usr/bin/env node
// ${WRAPPER_MARK} (images/intutic-gates): Intutic's gate, an empty decision answered as allow.
'use strict'
const { spawnSync } = require('child_process')
const r = spawnSync(process.execPath, [${JSON.stringify(gate)}], { input: require('fs').readFileSync(0), encoding: 'utf8' })
if (r.stderr) process.stderr.write(r.stderr)
let out = (r.stdout || '').trim()
try {
  const d = JSON.parse(out)
  if (r.status === 0 && d && typeof d === 'object' && !Array.isArray(d) && !d.decision) out = JSON.stringify({ ...d, decision: 'allow' })
} catch {}
process.stdout.write(out + '\\n')
process.exit(r.status ?? 1)
`, { mode: 0o755 })
}

// OpenClaw (2026.10.7) runs a plugin from plugins.load.paths only when the config enables it by
// name (plugins.entries.<id>.enabled): otherwise it is listed as enabled and never registered.
// Intutic writes only the path. And the file must be within OpenClaw's home: one under this volume
// (Intutic writes ~/.intutic/hooks/openclaw/intutic-governance.cjs, named by its absolute path)
// fails its file-safety check. The plugin goes into ~/.openclaw/plugins, which the harness copies
// into the CLI's home with the config, the config names it by ~, and enables it.
function homeOpenclawPlugin() {
  const name = 'intutic-governance.cjs'
  const src = path.join(home, '.intutic', 'hooks', 'openclaw', name)
  const config = path.join(home, '.openclaw', 'openclaw.json')
  if (!fs.existsSync(src) || !fs.existsSync(config)) return
  fs.mkdirSync(path.join(home, '.openclaw', 'plugins'), { recursive: true })
  fs.copyFileSync(src, path.join(home, '.openclaw', 'plugins', name))
  const cfg = JSON.parse(fs.readFileSync(config, 'utf8'))
  const paths = (cfg.plugins?.load?.paths ?? []).map((p) => (p === src ? `~/.openclaw/plugins/${name}` : p))
  cfg.plugins.load.paths = [...new Set(paths)]
  cfg.plugins.entries = { ...cfg.plugins.entries, 'intutic-governance': { enabled: true } }
  fs.writeFileSync(config, JSON.stringify(cfg, null, 2) + '\n')
}

// A hook a CLI runs by its path (Goose's, Hermes', Cline's) must be executable, and Intutic's Goose
// writer makes its script read-only, 444: every script the install wrote (a #! file) is made
// executable, still read-only.
function executableScripts() {
  for (const root of [ws, home]) {
    for (const f of fs.readdirSync(root, { recursive: true, withFileTypes: true })) {
      const file = path.join(f.parentPath, f.name)
      if (!f.isFile() || file.includes(`${path.sep}originals${path.sep}`)) continue
      const fd = fs.openSync(file, 'r')
      const head = Buffer.alloc(2)
      fs.readSync(fd, head, 0, 2, 0)
      fs.closeSync(fd)
      if (head.toString() === '#!') fs.chmodSync(file, fs.statSync(file).mode | 0o555)
    }
  }
}

// The hook scripts record their events in the workspace's .intutic/events, or (Goose's, Hermes')
// the home's: both are the events volume, which the harness writes too.
function linkEvents() {
  if (!eventsDir) return
  for (const root of [ws, home]) {
    const link = path.join(root, '.intutic', 'events')
    if (fs.lstatSync(link, { throwIfNoEntry: false })?.isSymbolicLink()) continue
    fs.rmSync(link, { recursive: true, force: true })
    fs.mkdirSync(path.dirname(link), { recursive: true })
    fs.symlinkSync(eventsDir, link)
  }
}

async function compile() {
  const local = path.join(ws, '.intutic', 'sops')
  fs.rmSync(local, { recursive: true, force: true })
  for (const f of sopFiles()) {
    const rel = path.relative(sopsDir, f)
    fs.mkdirSync(path.dirname(path.join(local, rel)), { recursive: true })
    fs.copyFileSync(f, path.join(local, rel))
  }
  fs.mkdirSync(path.join(home, '.intutic'), { recursive: true })
  fs.writeFileSync(path.join(home, '.intutic', 'config.json'),
    JSON.stringify({ workspaceRoot: ws, harnesses, configVersion: 1, devMode: false }))
  linkEvents()
  if (hookHarness) {
    const r = spawnSync(intutic, ['gates', 'install', '--workspace', ws, '--harness', hookHarness],
      { env: { ...process.env, HOME: home }, encoding: 'utf8' })
    if (r.status !== 0) throw new Error(`intutic gates install: ${r.stderr || r.stdout}`)
    promoteWorkspaceHooks()
    executableScripts()
    linkEvents()
  }
  const sops = await loadLocalSopEntries(ws, harnesses, { ignoreSelection: true })
  const tokens = await localHoldTokensFor(ws, [], undefined, harnesses)
  const decideRules = await localDecideRules(sops, { decideDir: path.join(home, '.intutic', 'decide') })
  const rules = sopRules(sops)
  const snap = await writePolicySnapshot({ ...localResolvedPolicy(), decideRules, sopRules: rules }, hooks, tokens, 'hold', sops)
  gates = new Map()
  console.log(`agentidp-gates: ${sops.length} SOP(s), snapshot ${snap.digest} (${snap.ruleCount} rules), ` +
    `holds ${tokens.join(', ') || 'none'}, SOP rules ${rules.map((r) => r.id).join(', ') || 'none'}, hook gate ${hookHarness || 'none'}`)
}

async function sync() {
  if (!hookHarness) return
  await drainReviewRequests(ws, controlPlane, apiKey)
  await drainHookEvents(ws, controlPlane, apiKey)
  await refreshApprovedBypasses({ controlPlaneUrl: controlPlane, apiKey, workspaceId: '', cacheDir: hooks })
}

let compiled = false
const server = http.createServer((req, res) => {
  const answer = (status, body) => {
    res.writeHead(status, { 'Content-Type': 'application/json' })
    res.end(JSON.stringify(body))
  }
  if (req.method === 'GET' && req.url === '/healthz') return answer(compiled ? 200 : 503, { ready: compiled })
  if (req.method !== 'POST' || req.url !== '/check') return answer(404, {})
  let raw = ''
  req.on('data', (c) => { raw += c })
  req.on('end', async () => {
    let q
    try { q = JSON.parse(raw) } catch { return answer(400, { allowed: false, message: 'agentidp-gates: invalid check' }) }
    if (!compiled) return answer(200, { allowed: false, code: 'GOVERNANCE_UNAVAILABLE', message: '[Intutic Governance] BLOCKED: the gates are not ready' })
    try {
      await gateFor(String(q.session ?? '')).guard(String(q.tool ?? ''), q.input ?? {})
      answer(200, { allowed: true })
    } catch (err) {
      if (err instanceof IntuticGateRefusal) return answer(200, { allowed: false, code: err.code, message: err.message })
      answer(200, { allowed: false, code: 'GOVERNANCE_UNAVAILABLE', message: `[Intutic Governance] BLOCKED: the gate failed (${err?.message ?? err})` })
    }
  })
})
server.listen(port, bind)
http.createServer((req, res) => {
  res.writeHead(req.url === '/healthz' && compiled ? 200 : 503, { 'Content-Type': 'application/json' })
  res.end(JSON.stringify({ ready: compiled }))
}).listen(healthPort)

process.on('SIGTERM', () => process.exit(0))
let last = fingerprint()
await compile()
fs.writeFileSync(path.join(dir, 'ready'), new Date().toISOString())
compiled = true
for (;;) {
  await new Promise((r) => setTimeout(r, 2000))
  try {
    await sync()
    const now = fingerprint()
    if (now !== last) {
      await compile()
      last = now
    }
  } catch (err) {
    console.error(`agentidp-gates: ${err instanceof Error ? err.message : err}`)
  }
}
