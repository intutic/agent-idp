# Security policy

## Reporting a vulnerability

**Do not open a public issue for a security problem.**

This repository is currently **private**, and GitHub's private vulnerability reporting is only
available on public repositories. Until it is made public, reach the maintainer directly through
GitHub ([@ishangupta-ds](https://github.com/ishangupta-ds)) and ask for a private channel before
sending details.

Once the repository is public, reporting moves to GitHub's private vulnerability reporting, on
the repository's Security tab — that channel is private to the maintainers and lets us publish an
advisory and a fix together. Whoever makes the repository public should enable it at the same
time and update this paragraph.

Please include: what an attacker gains, the affected version or commit, the resources and
configuration involved (CRDs, chart values, whether webhooks are enabled), and the smallest
reproduction you have.

## What to expect

A single maintainer runs this project today (see [MAINTAINERS.md](MAINTAINERS.md)), so treat these
as targets rather than guarantees: acknowledgement within 5 working days, an assessment with a
severity and a plan within 10, and a fix for a confirmed high-severity issue before any further
feature work. You will be credited in the advisory unless you ask otherwise.

## Supported versions

Agent-IDP has no released versions. The API is `v1alpha1`, the Helm chart installs `:dev` image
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
