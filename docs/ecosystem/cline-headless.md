# Cline headless: what the `cline` harness runs, and two upstream bugs

Observed 2026-10-25 against `cline` 3.0.73 (Apache-2.0), the Cline CLI that is also the agent of
Cline's VS Code extension, in a container with no route out and mockllm as its model.

## What the harness does

`images/harness-cline/main.py` runs Cline in print mode, once per turn:

- `cline auth -p openai -k <placeholder> -m <model> -b <session model URL>` and, with tools bound,
  `cline mcp add agentidp <shim MCP URL> --transport streamableHttp --yes`, in a HOME of the
  conversation's own (Cline honours `HOME`). Its own commands write its files, so their shape is
  Cline's in every version.
- `cline --json --auto-approve true -- <turn>`. The JSON events are the turn's steps
  (`content_start`/`content_end` of a tool, reasoning); `run_result` is the answer, and a
  `finishReason` other than `completed` fails the turn. A cancel stops the process group.
- The turn carries the conversation so far, since print mode cannot resume a session. The
  workspace keeps the files.
- `AGENTS.md` in the working directory holds the system message; Cline reads it as standing rules.

## Bug 1: a named provider loses its saved base URL

With the provider saved by `cline auth -p openai -b http://<host>/v1`, a run that names the
provider calls the provider's default endpoint, not the saved one:

- `cline --acp` with `CLINE_PROVIDER=openai-compatible`: `session/prompt` fails with
  `getaddrinfo ... api.openai.com`. ACP mode builds its session config from the provider id, model
  id and `CLINE_API_KEY` (`buildConfig`), without the saved settings' `baseUrl`. Without
  `CLINE_PROVIDER` it opens a session only for the `cline`, `cline-pass` or `openai-codex` auth
  methods, and then uses Cline's own provider.
- `cline --json -P openai-compatible -m <model> "<prompt>"`: the same.
- `cline --json "<prompt>"` (no `-P`, no `-m`): the saved provider whole, base URL included. The
  harness uses this.

`--config`, `--data-dir`, `CLINE_DIR`, `CLINE_DATA_DIR` and `CLINE_PROVIDER_SETTINGS_PATH` change
nothing. The provider table has no environment variable for a base URL.

## Bug 2: print mode cannot resume a session

`cline --json --id <session-id> "<prompt>"` fails `JSON output mode requires a prompt argument or
piped stdin`: `--id` switches the run to interactive chat and drops the prompt. Piping the prompt
on stdin fails the same way: the check runs before stdin is read.

## Smaller things the harness works around

- A prompt of one word with no whitespace (`cline --json hello`) is refused as an unknown command.
  The harness appends a newline to such a turn, and passes the turn after `--` so one starting
  with `-` is not read as a flag.
- Cline offers its own team, sub-agent and web tools beside the bound ones; the sandbox's egress
  policy decides what `fetch_web_content` reaches.

## Upstream

When the user approves, an issue to `cline/cline` for each bug, with the reproductions above. Once
bug 1 is fixed the harness can move to ACP (`arc_acp`, one process per conversation, sessions
resumed by `session/load`), and the history replay goes.
