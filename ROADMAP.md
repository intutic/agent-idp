# Roadmap

What comes next, in order. Each finished milestone has a live end-to-end gate; M0 to M70 are done
([docs/lanes/](docs/lanes/) records the runs that needed more than a local cluster).

## Now: a first release

- Version tags, with the chart and the platform images published for amd64 and arm64.
- A core set of the end-to-end gates running on GitHub, not only on a maintainer's machine.
- A second maintainer, from another organization ([MAINTAINERS.md](MAINTAINERS.md)).

## Next: proof on real hardware

- The efficiency findings on Kubernetes nodes with real GPUs. So far they have run on simulated GPUs
  and on metrics recorded from real ones.
- Disaggregated prefill and decode on two GPUs: built, and never run on them.

## Later: stability

- `v1` of the API, once adopters have used `v1beta1`. Until then a field can still change, and the
  release notes will say so.
- The [Agent Runtime Contract](docs/spec/agent-runtime-contract.md) as a specification that other
  platforms adopt. It has been proposed to kagent, agent-sandbox and agentgateway
  ([docs/rfcs/](docs/rfcs/)).

## Waiting on something else

[docs/roadmap/deferred.md](docs/roadmap/deferred.md) lists every deferred item with the event that
un-defers it, such as an upstream release. Examples: virtual machine sandboxes on vm-api, GPUs for
agents on Agent Substrate, and memory-preserving pause outside GKE.

## Not planned

New engines. Every capability wraps an existing upstream project
([CONTRIBUTING.md](CONTRIBUTING.md#before-you-write-code)).

To propose something, open an issue.
