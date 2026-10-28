# Gemini CLI upstream: hooks do not run in ACP mode

Filed as [google-gemini/gemini-cli#30005](https://github.com/google-gemini/gemini-cli/issues/30005)
(2026-10-28); Intutic's side: [intutic/intutic#396](https://github.com/intutic/intutic/issues/396).
Found while gating Gemini CLI's own tools with Intutic's hooks (docs/guides/intutic.md, contract
ARC-24). Read from the v0.65.0 source (also unchanged on `main` as of 2026-10-28) and reproduced
against our mockllm, never against a Google endpoint.

## The issue

**Title.** `BeforeTool` and `AfterTool` hooks do not run when Gemini CLI is driven over ACP
(`gemini --acp`).

**Where.** `packages/cli/src/acp/acpSession.ts`, `runTool`. It builds the invocation, asks for
permission when the tool needs confirmation, then calls `invocation.execute(...)` directly. The
scheduler's path, `packages/core/src/scheduler/tool-executor.ts`, calls
`executeToolWithHooks(...)` (`packages/core/src/core/coreToolHookTriggers.ts`), which fires
`hookSystem.fireBeforeToolEvent` and `fireAfterToolEvent` around the call. The ACP path never does.

**Effect.** Every hook in `settings.json` (user, project or system) is skipped for every tool an
ACP client runs: a `BeforeTool` hook that would block a `run_shell_command` call does not, and an
`AfterTool` hook sees nothing. An editor or platform driving Gemini CLI over ACP cannot enforce a
policy through hooks, though the same settings do in `gemini -p`.

**Repro.**

1. In `~/.gemini/settings.json`, a `BeforeTool` hook matching `.*` whose command exits 2.
2. `gemini -p "run echo hi" --approval-mode yolo`: the shell call is blocked (the hook ran).
3. The same prompt over ACP (`gemini --acp --approval-mode yolo`, `session/new`, `session/prompt`):
   the shell call runs, and the hook's command is never started.

**Expected.** `runTool` runs the call through `executeToolWithHooks`, as the scheduler does, so
the ACP path fires the same hooks: a blocking `BeforeTool` result answers as the tool's error,
and `AfterTool` sees the result.

**Suggested change.** In `runTool`, replace `invocation.execute({...})` with
`executeToolWithHooks(invocation, fc.name, abortSignal, tool, undefined, undefined,
this.context.config)`, and add an ACP test with a blocking `BeforeTool` hook beside
`acpSession.test.ts`'s tool tests.

## Until then

The platform's `gemini` class does not claim `intuticHooks`: its own tools (shell, file edits) are
not gated by a hook. Its calls to platform tools still are, by the harness shim's gate (ARC-23),
and its model's tool calls by the Intutic proxy (ARC-22). Once a release runs hooks over ACP, the
class gets `intuticHooks: antigravity` back (Intutic's installer writes Gemini CLI's
`BeforeTool` settings under that name), and ARC-24 checks it.
