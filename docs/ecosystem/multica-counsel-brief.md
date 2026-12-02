# Multica connector: brief for counsel

**Asked of counsel:** two questions, below, before the Multica runtime connector is offered to anyone
outside the project's maintainers. Until they are answered the connector is built and tested but not
offered, advertised or enabled by default ([multica.md](multica.md)).

## What the connector is

Multica (github.com/multica-ai/multica) is a task board on which AI coding agents work issues. Its
server hands each task to a *runtime*: a process that claims tasks over an HTTP API and runs them.
Multica ships its own runtime, a CLI daemon. Agent-IDP's `RuntimeConnector` is a second runtime: it
speaks the same API, and runs each task as a turn of an agent on the Agent-IDP platform.

The connector is our code (`pkg/connector/multica`, `cmd/connector`), Apache-2.0 like the rest of the
project. A Multica server is the other party; the connector is its client.

## The license

Multica is published under the "Multica License": Apache-2.0 with additional conditions from its
copyright holder. One of them (numbered 1a in the license as read on 2026-10-24) forbids using the
Multica source to provide a hosted service to third parties, or embedding Multica as a component of
a product, without a commercial license. Counsel should read the license text itself; this is a
summary.

## What was done, in order

1. **2026-10-24, scoping (before any code).** To find the protocol's endpoint names and message
   shapes, the research that planned this work read parts of Multica's public source code on GitHub.
   Nothing was copied from it into the repository.
2. **2026-10-24, observation.** Multica's published container images (backend and web, v0.7.0) and
   its CLI daemon (release v0.7.0, checksum-verified) were run on one maintainer's machine, for
   internal testing only, with telemetry off, against a test account. A logging proxy of our own
   recorded the HTTP and WebSocket traffic between the daemon and the server.
3. **The protocol record.** From that traffic, the protocol was written down in our own words:
   [multica-runtime-protocol.md](multica-runtime-protocol.md). It describes endpoints, fields and
   behaviour; it contains no Multica code.
4. **Clean-room implementation.** The connector and its test double (`images/mock-multica`) were
   written from that record only ([multica.md](multica.md#the-clean-room-rules)). No Multica code,
   types, comments or test fixtures are in the repository, and no Multica binary is in any image.
5. **2026-10-25.** The observation stack, the Multica images and the downloaded CLI were deleted from
   the machine.
6. **2026-10-25, a second observation.** To record what a claimed task carries beyond the basic
   flow, the same published images were self-hosted again, internal testing only, telemetry off,
   against a test account; no Multica CLI. A client of ours played the runtime and recorded the
   server's answers through the same proxy. The record grew ("The second run" in the protocol
   record), the connector was extended from it, and the stack and images were deleted again.

The same person did the scoping research (step 1) and wrote the implementation (step 4).

## The two questions

1. **Separation.** Step 1 read Multica's source before the implementation was written, and by the
   same author. Does that call for a stricter separation before the connector is offered? For
   example: a second engineer, who has not read the source, re-derives the protocol record from
   observed traffic alone, and the connector is checked against that record.
2. **Hosted service.** Agent-IDP would let its users connect their own Multica servers to agents
   that Agent-IDP runs. No Multica code is shipped or run by Agent-IDP. Does operating such a
   Multica-compatible runtime as a hosted service for Multica users need a commercial license from
   Multica's copyright holder?

## What stays gated until counsel answers

- The connector is not offered, advertised or enabled by default, and it is not offered to anyone
  outside the maintainers (docs/roadmap/deferred.md, "Offer the Multica runtime connector to third
  parties").
- The protocol record grows only from observation: a behaviour it doesn't describe is observed first
  (against a Multica server run for internal testing), then recorded, then implemented.

Counsel's answer, and any conditions, should be recorded in [multica.md](multica.md) under "Before
offering it to third parties", and the deferred.md row closed with it.

## Answer (2026-12-02)

Counsel approved offering the connector: no stricter separation and no commercial license, under
four conditions. The answers, the similarity scan behind the first, and the conditions are in
[multica.md](multica.md#before-offering-it-to-third-parties). The gate above is lifted; the
observation-first rule for the protocol record stays.
