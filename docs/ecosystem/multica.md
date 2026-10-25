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

Until then the connector is built, tested and documented. It is not offered, advertised or
enabled by default. The facts and the two questions are set out for counsel in
[multica-counsel-brief.md](multica-counsel-brief.md).
