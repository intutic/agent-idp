// agentidp-gate.mjs: a Cordis plugin that asks Intutic's tool-call gate before each of dsh's own
// tool calls (its shell, file edits), as Intutic's own dsh plugin (@intutic/gate/dsh) does on the
// same event, tools/pre-execute. The gate is the sandbox's intutic-gates sidecar
// (AGENTIDP_INTUTIC_GATE_URL), which runs Intutic's Gate on the policy's SOPs and turns a hold into
// the platform's ApprovalRequest; Intutic's plugin would call a control plane's routes the
// platform does not serve. main.py loads it into the headless profile (cordis.patch.yml) when the
// policy's gates cover dsh's own tools.
//
// A refusal is a deny, which dsh answers as the tool's error, so the model reads why; an allowed
// call goes on down the waterfall (dsh's own approval included); a gate that cannot answer denies.

export const name = 'agentidp-intutic-gate'
export const inject = ['tools']

function input(args) {
  return args !== null && typeof args === 'object' && !Array.isArray(args) ? args : { args: [args] }
}

export function apply(ctx) {
  const url = process.env.AGENTIDP_INTUTIC_GATE_URL
  const session = process.env.AGENTIDP_INTUTIC_SESSION || ''
  ctx.on('tools/pre-execute', async (exec, next) => {
    if (!url) return { kind: 'deny', reason: '[Intutic Governance] BLOCKED: no tool-call gate is set' }
    let answer
    try {
      const res = await fetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ tool: exec.name, input: input(exec.arguments), session }),
        signal: AbortSignal.timeout(30_000),
      })
      answer = await res.json()
    } catch (err) {
      return { kind: 'deny', reason: `[Intutic Governance] BLOCKED: the tool-call gate could not be reached (${err}); ${exec.name} was not run` }
    }
    if (answer?.allowed) return next()
    return { kind: 'deny', reason: answer?.message || `[Intutic Governance] BLOCKED: ${exec.name} was refused` }
  })
}

export default { name, inject, apply }
