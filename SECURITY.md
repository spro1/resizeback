# Security

## Reporting a vulnerability

Please do not open a public issue. Use GitHub's private reporting: the **Security** tab of this repository, then **Report a vulnerability**.

You can expect a first answer within 14 days. Once a fix is released, the report is published as a security advisory, with credit unless you prefer otherwise.

## Verifying releases

Release images and checksums are signed by the release workflow, and the image carries an SBOM and build provenance. See [docs/usage.md](docs/usage.md#verifying-a-release).

## Supported versions

Before v1.0, only the latest release gets security fixes.

## What the operator can reach

Useful when judging whether something is a vulnerability:

- It holds a Git credential with write access to contents and pull requests of the repositories it proposes to.
- It renders Helm charts and Kustomize builds from those repositories, and downloads the chart dependencies and remote bases they name. Whoever can write to such a repository can make the operator fetch from hosts of their choice.
- It accepts only `https://` repository URLs. Paths cannot leave the checkout, and a repository with a symbolic link that points outside it is refused.
- It never changes workloads in the cluster: it reads workloads, autoscalers and Argo CD Applications, reads Secrets in its own namespace only, and writes only its own custom resources, events and its leader-election lease.
