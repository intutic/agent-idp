# Security policy

## Reporting a vulnerability

**Do not open a public issue for a security problem.**

Report it through GitHub's private vulnerability reporting:
[open a report](https://github.com/intutic/agent-idp/security/advisories/new), or use "Report a
vulnerability" on the repository's Security tab. Only you and the maintainers see it, and an advisory
and its fix can be published together.

Please include: what an attacker gains, the affected version or commit, the resources and
configuration involved (CRDs, chart values, whether webhooks are enabled), and the smallest
reproduction you have.

## What to expect

A single maintainer runs this project today (see [MAINTAINERS.md](MAINTAINERS.md)), so treat these
as targets rather than guarantees: acknowledgement within 5 working days, an assessment with a
severity and a plan within 10, and a fix for a confirmed high-severity issue before any further
feature work. You will be credited in the advisory unless you ask otherwise.

## Supported versions

Agent-IDP has no released versions. The API is `v1beta1`, the Helm chart installs `:dev` image
tags, and only `main` is supported — fixes land there and nowhere else. Do not run this in
production; nothing about the current state is stabilised or supported for that.

## Scope

In scope: privilege escalation through the operator's RBAC or its webhooks; bypassing
`GuardrailPolicy`, `ApprovalPolicy`, `ProviderPolicy` or Tenant residency enforcement; leaking
credentials brokered by `ToolBinding` or `MemoryBinding`, including through logs, status or
telemetry; cross-tenant or cross-agent access to memory, metering data or SPIFFE identity;
anything that makes an `AgentCard` misrepresent what an agent can actually do.

Out of scope: vulnerabilities in the upstreams this project composes (kagent, agentgateway,
SPIRE, LiteLLM, Argo, Open Cluster Management, External Secrets, and the rest) — report those to
the upstream, and tell us too if Agent-IDP's defaults make them materially worse. Also out of
scope: the deliberately insecure development defaults in `charts/agent-idp/dev-values.yaml` and
`hack/kind/bootstrap.sh` (dummy keys, test doubles, disabled network policy), which exist for the
kind lane only and are documented as such.
