# Roadmap

Dates are targets, not promises. Each release has a criterion that tells whether it is done.

| Version | Target | Scope | Done when |
| --- | --- | --- | --- |
| v0.1 (first public release) | released November 2026 | The three CRDs, VPA input, Argo CD resolver (single source), manual `SourceBinding`, Helm values, Kustomize and plain manifests, render verification, grouped GitHub pull requests, GitHub App auth, dry-run mode, cluster name in branch names, KRR input in the CLI | One `ResizePolicy` produces pull requests on a real cluster and repository, with zero wrong pull requests |
| v0.2 | May 2027 | Flux resolver, Helm chart for installing, kind end-to-end tests in CI, krew plugin (`kubectl resizeback diff`), CronJobs and init containers | The Flux resolver needed no change in `core/` or the core controller; the plugin is in krew-index |
| v0.3 | August 2027 | GitLab, Argo CD multi-source Applications and ApplicationSets, Prometheus metrics, savings in the pull request body, an allow-list of hosts that rendering may reach | At least one adapter or fix from an outside contributor is merged |
| v1.0-rc | November 2027 | API promoted to `v1beta1` with a conversion path, upgrade guide, security review, documented release process | The project meets the criteria it would need to apply to the CNCF Sandbox |

## Beyond features

- Maintainers from more than one organization.
- Publicly listed adopters.

To propose something that is not here, open an issue.
