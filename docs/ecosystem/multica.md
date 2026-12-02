# Multica: how this project integrates with it

[Multica](https://github.com/multica-ai/multica) is a task board on which coding agents work as
teammates. A runtime (Multica's own daemon, or any service that speaks its runtime protocol)
claims tasks from a Multica server and runs them. This project can be that runtime: a
`RuntimeConnector` registers runtimes in a Multica workspace and runs each claimed task as a turn
of a platform agent, in its gVisor sandbox (see [multica-runtime.md](../guides/multica-runtime.md)).

This page sets the rules for that work. They exist because of Multica's license.

## The license

Multica is published under the "Multica License": Apache-2.0 plus additional conditions from
its copyright holder. One of those conditions forbids using the Multica source to provide a
hosted service to third parties, or embedding Multica as a component of a product, without a
commercial license. Read the full text in Multica's `LICENSE` before relying on this summary.

So this project ships **no Multica code**: no vendored packages, no copied types, and no Multica
binary (CLI or daemon) in any image. What it ships is its own implementation of the runtime
protocol, the same way any client of a published API does.

## The clean-room rules

1. **The protocol has one description in this repository:**
   [multica-runtime-protocol.md](multica-runtime-protocol.md). It records endpoints, message
   shapes and behaviour, taken from Multica's public documentation and from requests observed
   on the wire against a Multica server.
2. **The bridge is written from that document only.** Whoever writes or changes
   `pkg/connector/multica` or `images/mock-multica` works from the protocol document and the
   wire, not from Multica's source. A behaviour the document does not cover is first observed,
   then added to the document, then implemented.
3. **Nothing is copied.** No code, comments, type definitions or test fixtures come from
   Multica's repository, even where the license would allow it for internal use.
4. **The test double is ours.** `images/mock-multica` implements the protocol document. The e2e
   specs run against it. A real Multica server is used only for interop checks, run internally.

## Before offering it to third parties

The research that scoped this integration (2026-10-24) read parts of Multica's source to learn
the protocol's identifiers. Counsel must review two questions **before the connector is offered
to anyone outside the maintainers**:

- Whether that research calls for a stricter separation: for example, a different engineer
  re-deriving the protocol document from the wire alone.
- Whether operating a Multica-compatible runtime as a hosted service for Multica users needs a
  commercial license from Multica's copyright holder, even with no Multica code shipped.

The facts and the two questions are set out for counsel in
[multica-counsel-brief.md](multica-counsel-brief.md).

**Counsel approved offering the connector on 2026-12-02**, on these answers:

- **Separation: no stricter separation is needed.** What the research took from Multica's source
  was the protocol's endpoint and field names: functional interface facts, not protected
  expression. A similarity scan on 2026-12-02 backs the record. It compared the connector and
  the test double (`pkg/connector/multica`, `cmd/connector`, `images/mock-multica`) with Multica's
  Go source at commit `461bfe7`, MOSS-style (25-token windows). No comment in our code matches
  one of Multica's. 0.8% of our fingerprints occur in Multica's code (0.2% for unrelated platform
  code of similar size), and every match is a generic Go idiom (reading and decoding a response
  body, sorting map keys) or a protocol identifier (`/api/daemon/register`, `workspace_id`,
  `daemon:task_available`). The scan reported only our side of each match, so nobody read
  Multica's source.
- **Hosted service: no commercial license is needed.** The license's condition 1a restricts using
  "the Multica source code" to provide a hosted service, or embedding Multica in a product.
  Agent-IDP does neither: it ships and runs no Multica code, and each user connects their own
  Multica instance, which Multica's licensing FAQ treats as that user's internal use. The
  connector runs only the tasks the user's own people assign; it creates no work on their board.

These conditions hold for as long as the connector is offered:

1. **The platform never hosts or operates a Multica server** for its users. Each user connects
   their own: self-hosted, or their own Multica Cloud account, under their own Multica terms.
2. **No Multica code, types, fixtures, binaries or images** enter this repository or any image.
   The clean-room rules above stay in force.
3. **"Multica" names only compatibility.** No Multica logo, and no Multica user interface.
4. **Review again** if Multica changes condition 1 of its license, or if the platform's offering
   changes (for example, Multica boards hosted by the platform).

The connector stays opt-in: a `RuntimeConnector` exists only when a user creates one.
