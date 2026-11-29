# Contributing

Issues and pull requests are welcome. Issues labeled `good first issue` are sized for a first contribution.

## Development

You need Go (the version in `go.mod`) and git. No cluster is needed.

```sh
make test       # go vet and all tests
make generate   # after editing api/: deepcopy, CRDs, RBAC
make e2e        # the operator on a kind cluster, about five minutes; needs kind, helm and docker
```

CI runs all three and fails when generated files are out of date.

## What a pull request needs

- **A test for changed behavior.** `core/` is tested against the chart and manifests in `core/testdata/`; the controller is tested against a fake cluster and a local git repository.
- **No wrong edits.** The project's rule is that it opens a pull request only when it is certain. A change that makes it edit more cases must also show that it refuses the cases it cannot verify.
- **`core/` stays independent.** It must not import Kubernetes clients, CD tools, recommendation sources or Git providers.
- **A sign-off on every commit** (see below).

## Sign-off (DCO)

Every commit must carry a `Signed-off-by` line from its author, which certifies the [Developer Certificate of Origin](https://developercertificate.org/). Add it with `git commit -s`. To fix existing commits: `git rebase --signoff main`.

## Adding an adapter

A new CD tool implements `SourceResolver` in `internal/controller/` (see `argocd.go`). GitHub is the only Git host so far and has no interface yet (`github.go`); a second host is the moment to extract one, so open an issue first. An adapter should need no change in `core/`.

## Reporting security problems

Not in public issues. See [SECURITY.md](SECURITY.md).

## Conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
