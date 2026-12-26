# Maintainers

| Name | GitHub ID | Company |
| --- | --- | --- |
| Ishan Gupta | [@ishangupta-ds](https://github.com/ishangupta-ds) | Intutic AI |

Agent-IDP currently has a single maintainer. That is a real limitation, not an omission: it means
there is no second approver for changes, and no continuity if that maintainer steps away. CNCF does
not require more than one for a Sandbox application, but its reviewers weigh it
([docs/ecosystem/cncf-sandbox-application.md](docs/ecosystem/cncf-sandbox-application.md)), so growing
this list comes first.

## Becoming a maintainer

There is no formal ladder yet. The practical path is a track record of merged, reviewed
contributions and demonstrated judgement about the project's boundaries — especially its rule
that every capability wraps an existing upstream rather than reimplementing one. Open an issue
proposing yourself, or ask an existing maintainer.

## What a maintainer is expected to hold to

- Every milestone-sized change carries a live end-to-end gate, not only unit and envtest coverage.
- Findings that contradict the project's story get written up plainly (see
  [docs/lanes/live-gke-lanes.md](docs/lanes/live-gke-lanes.md) for the shape of that), rather than
  smoothed over or quietly deferred.
- A provider or integration that cannot be implemented honestly stays a visible, deferred stub
  reporting an Unknown condition — never a silent no-op.
