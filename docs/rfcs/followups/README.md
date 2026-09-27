# Follow-up material for the filed RFCs

Every RFC we filed ends with an offer: *"happy to paste the checker, the harnesses, or a
reproduction — say the word."* That offer is where a proposal either becomes a conversation
or goes stale, and the window is short: a maintainer who asks on a Tuesday has moved on by
Friday. So the material is prepared **before** anyone asks, and lives here.

Nothing in here links back to this repository. That is the same rule as the RFCs themselves
([../README.md](../README.md)) — a maintainer should never have to leave the thread.

## What to send, per thread

| If they ask | Send |
|---|---|
| "how do you check this?" / "is the contract testable?" | [`arc_check.go.txt`](arc_check.go.txt) — as a gist, or inline in a fenced block |
| "show me a conforming agent" | the harness sources (see below) |
| "can you reproduce it?" | the reproduction steps from the issue body, re-run against current upstream first |

## arc_check.go.txt

The Agent Runtime Contract checker, flattened into **one file with no dependencies beyond
the Go standard library**. This is the same implementation our e2e suite runs, not a
simplified retelling: `pkg/harness/conformance` plus its CLI, merged into one `main` package
by `hack/gen-arc-check.py`. Don't edit it by hand: regenerate it, and `make verify-generate`
fails when the committed copy is stale. The hand-made copy had stopped at ARC-8 after ARC-9
landed.

```sh
go run arc_check.go -url http://your-agent.example/
go run arc_check.go -url http://gw/a2a/ns/name/ -expect-card-url http://gw/a2a/ns/name/
```

It prints one line per requirement and exits non-zero if any MUST fails. The first copy
was verified 2026-09-21 against a live kagent-routed agent through agentgateway (8/8,
CONFORMANT); being generated, it now gives the in-repo checker's verdict by construction.

The `.txt` extension is deliberate — it keeps the file out of `go build ./...`, since it is
a second `main` package carrying copies of symbols that already exist in this module. Rename
it when sending.

## Harness sources

Two conforming reference harnesses, both small and self-contained:

- **Go** — `images/harness-echo/main.go` (~270 lines). Serves the card and `message/send`,
  echoes the prompt. This is the one to send when someone wants "the smallest thing that
  satisfies the contract".
- **Python** — `images/harness-chat/main.py`. A demo harness, not a coding agent;
  send it only when asked specifically about a non-Go implementation.

Both are single files with no framework. Read before sending, in case a path or an internal
name has drifted into them.

## Before you reply

Re-run whatever you are about to claim. The KAITO issue drew a fix within a day because its
reproduction was current and exact; a stale command in a reply costs more credibility than
the reply earns.
