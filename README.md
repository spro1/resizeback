# resizeback

[![ci](https://github.com/spro1/resizeback/actions/workflows/ci.yaml/badge.svg)](https://github.com/spro1/resizeback/actions/workflows/ci.yaml)
[![release](https://img.shields.io/github/v/release/spro1/resizeback)](https://github.com/spro1/resizeback/releases/latest)
[![status](https://img.shields.io/badge/status-alpha-orange)](ROADMAP.md)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

**English** | [한국어](README.ko.md) · [Try it in five minutes](#try-it-in-five-minutes)

A Kubernetes operator that writes resource recommendations back to Git as pull requests.

The Vertical Pod Autoscaler knows what your workloads actually use. In a GitOps setup it cannot act on that: if it changes pods directly, the cluster drifts from Git and the CD tool puts the old values back. So the recommendations sit in a dashboard, and someone edits values files by hand, or nobody does.

resizeback closes that loop the GitOps way. It finds the file a container's `resources` come from, edits only those values, checks by rendering that the edit does exactly what was intended, and opens a pull request. Nothing changes in the cluster until a person merges it and your CD tool syncs.

- **Works on the real source**: Helm values files, Kustomize patches and plain manifests. For Helm, the values key behind a container is detected by rendering, not guessed from its name.
- **Leaves the file alone**: comments, ordering and formatting stay. Only the values change.
- **Refuses when unsure**: if it cannot prove an edit is right, it opens no pull request and says why.
- **Stays out of the cluster**: it reads workloads and recommendations. It writes only its own resources.

Status: alpha (`v1alpha1`). Start with dry-run mode.

## What a pull request looks like

A real one, opened by the operator on a Helm values file ([all three demo pull requests](docs/demo.md)). Only the values change; comments and layout stay.

```diff
 api:
   # Sized for the launch-day peak. Nobody has looked at it since.
   resources:
     requests:
-      cpu: 500m      # per pod
-      memory: 512Mi
+      cpu: 250m      # per pod
+      memory: 384Mi
     limits:
       cpu: "1"
       memory: 1Gi
```

## Try it in five minutes

This needs [kind](https://kind.sigs.k8s.io/), Helm and Docker, and no Git credentials: the policy runs in dry-run mode against the [demo sources](demo) in this repository, so nothing is pushed anywhere.

```sh
kind create cluster --name resizeback-demo
helm install metrics-server metrics-server --repo https://kubernetes-sigs.github.io/metrics-server \
  -n kube-system --set 'args={--kubelet-insecure-tls}'
helm install vpa vertical-pod-autoscaler --repo https://kubernetes.github.io/autoscaler -n kube-system

# The operator.
docker build -t resizeback:dev . && kind load docker-image resizeback:dev --name resizeback-demo
kubectl apply -f config/crd -f config/manager.yaml -f config/rbac

# A demo workload, and a VPA that only recommends.
kubectl apply -k demo/kustomize/overlays/prod
kubectl apply -f config/demo/vpa.yaml
kubectl wait --for=condition=RecommendationProvided vpa/prod-web --timeout=5m   # about a minute

# Where the workload lives in Git, and a dry-run policy.
kubectl apply -f config/demo/policy.yaml
kubectl wait --for=jsonpath='{.status.lastRunTime}' resizepolicy/demo --timeout=2m
kubectl get resizepolicy,resizeproposal
kubectl get resizeproposal prod-web -o jsonpath='{range .spec.changes[*]}{.field}{"\t"}{.from}{" -> "}{.to}{"\n"}{end}'
```

The proposal says what the pull request would change in `demo/kustomize/overlays/prod/resources.yaml`. The web server is idle, so both requests go down, by at most 50% (CPU) and 25% (memory) in one step:

```
NAME                                    PHASE    PR
resizeproposal.resizeback.io/prod-web   DryRun

requests.cpu     400m -> 200m
requests.memory  400Mi -> 300Mi
```

To get real pull requests, point a `SourceBinding` at a repository of your own, add a credential Secret (`config/samples/git-credentials.yaml`) and remove `dryRun`. Clean up with `kind delete cluster --name resizeback-demo`.

## How it works

```
 VPA recommendation ─┐
                     ├─▶ decide ─▶ edit the file ─▶ render and verify ─▶ pull request ─▶ you merge ─▶ CD syncs
 ResizePolicy ───────┘                  ▲
                                        │
                     SourceBinding: where the workload lives in Git,
                     found through Argo CD or written by hand
```

1. On a `ResizePolicy`'s schedule, the operator reads the namespace's Deployments, StatefulSets and DaemonSets and their VPA recommendations.
2. It finds where each workload comes from, a `SourceBinding`: from the Argo CD Application that manages it, or from one you wrote.
3. It decides what to propose: small differences are ignored, and one step never cuts CPU by more than 50% or memory by more than 25%.
4. It clones the repository, edits the values, renders again, and checks that the target container got the wanted values and nothing else moved.
5. It opens one pull request per application, or updates the one that is already open, and records the state in a `ResizeProposal`. Closing the pull request means no: it will not ask again for 30 days. When a recommendation comes to match Git, the workload is taken out of the pull request again.

All numbers are per-policy settings. Details: [docs/architecture.md](docs/architecture.md).

## Documentation

| | |
| --- | --- |
| [docs/usage.md](docs/usage.md) | Install, credentials, policies, bindings, reading results, the CLI |
| [docs/architecture.md](docs/architecture.md) | How it is built, how edits are verified, where new CD tools and Git hosts plug in |
| [docs/resolver.md](docs/resolver.md) | Supporting another CD tool: a walk through the Argo CD resolver |
| [docs/demo.md](docs/demo.md) | A recorded run on three repositories, with the pull requests it opened |
| [demo/](demo) | The sample applications used above |

## How it compares

| | Finds recommendations | Changes the workload | Fits GitOps |
| --- | --- | --- | --- |
| VPA in `Auto` mode | yes | directly, in the cluster | no: the cluster drifts from Git |
| VPA in `Off` mode, Goldilocks, KRR | yes | no: they report, you edit | yes, by hand |
| resizeback | no: it uses VPA's (or KRR's, in the CLI) | through a pull request | yes |

It does not compute recommendations and does not replace those tools. It takes their output the last step.

## Without the operator

The same logic is available as a CLI for CI or a quick look, and as a Go package ([`core/`](core)) that imports no Kubernetes client, CD tool or Git host:

```sh
go build ./cmd/resizeback
./resizeback detect -chart demo/helm/charts/shop -values demo/helm/charts/shop/values-prod.yaml -release shop
```

```go
src := core.Source{Root: "/path/to/checkout", Path: "charts/shop",
	Release: core.Release{Name: "shop"}, ValueFiles: []string{"values.yaml", "values-prod.yaml"}}

// What Git says the container gets now.
current, err := src.Current("Deployment", "api")

// Edit the file that sets it. Nothing is written unless rendering confirms the edit.
file, err := src.Apply(core.Container{Kind: "Deployment", Name: "api", Container: "api"},
	core.Changes{"requests.cpu": "200m"})
```

## Not supported yet

Flux, GitLab, Argo CD multi-source Applications, ApplicationSets and inline Helm values, charts pulled from a Helm repository, Kustomize overlays where nothing under the overlay sets the container's resources, CronJobs and init containers. See the [roadmap](ROADMAP.md).

## Security

- The operator holds a Git credential that can write contents and pull requests. Prefer a GitHub App installed only on the deployment repositories.
- Rendering runs Helm templates and Kustomize builds from the repositories it is pointed at, and downloads the chart dependencies and remote bases they name.
- Only `https://` repository URLs are accepted. Paths cannot leave the checkout, and a repository with a symbolic link that points outside it is refused.

More in the [architecture document](docs/architecture.md#security-model). To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Contributing

Issues labeled [`good first issue`](https://github.com/spro1/resizeback/labels/good%20first%20issue) are sized for a first contribution, and adapters for other CD tools and Git hosts are [wanted](https://github.com/spro1/resizeback/labels/help%20wanted). See [CONTRIBUTING.md](CONTRIBUTING.md).

```sh
make test       # unit and controller tests; needs git, no cluster
make generate   # after editing api/: deepcopy, CRDs, RBAC
make survey     # measure values key detection on public Helm charts
```

## License

Apache 2.0.
