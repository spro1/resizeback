# resizeback

A Kubernetes operator that writes resource recommendations back to Git as pull requests.

Vertical Pod Autoscaler knows what your workloads actually use, but in a GitOps setup it cannot apply that: if it changes pods directly, the cluster drifts from Git and the CD tool reverts it. This operator closes the loop the GitOps way. It finds the file a workload's `resources` come from, edits only those values, and opens a pull request. Nothing in the cluster changes until a person merges it and the existing CD tool (Argo CD, for example) syncs.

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
kubectl wait --for=jsonpath='{.status.recommendation}' vpa/prod-web --timeout=5m   # about a minute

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
VPA recommendation      ResizePolicy            Git repository             Git host
        │                     │                       │                       │
        ▼                     ▼                       ▼                       ▼
 1. read usage ──▶ 2. decide (core) ──▶ 3. edit and verify (core) ──▶ 4. pull request
                          ▲                       ▲
                          │                       │
                   thresholds, bounds       SourceBinding: from the CD tool
                                            (Argo CD) or written by hand
```


1. On each `ResizePolicy` schedule, it reads the Deployments, StatefulSets and DaemonSets of the namespace and their VPA recommendations.
2. It finds where each workload comes from (a `SourceBinding`): from the Argo CD Application that manages it, or from a binding written by hand.
3. It clones the repository and changes only the relevant values in Helm values files, Kustomize patches or plain manifests. Comments and formatting are untouched.
4. It renders the result again and checks that the target container, and nothing else, got the wanted values. When it is not certain, it opens no pull request.
5. It opens or updates one pull request per application and records the state in a `ResizeProposal`.

For Helm, the values key behind a container's resources is detected, not guessed: the chart is rendered with a marker value in every candidate key to see which container receives it.

## Install

```sh
docker build -t resizeback:dev .
kubectl apply -f config/crd -f config/manager.yaml -f config/rbac
kubectl apply -f config/samples/git-credentials.yaml   # after filling in credentials
kubectl apply -f config/samples/policy.yaml
kubectl get resizepolicy,sourcebinding,resizeproposal -A
```

The VPA recommender must be installed, and each workload needs a VerticalPodAutoscaler object (`updateMode: "Off"` is enough).

To see what would be proposed before giving the operator write access, set `spec.pullRequest.dryRun: true` on the policy: nothing is pushed, and the result shows up in `kubectl get resizeproposal` with phase `DryRun`.

When several clusters propose to the same repository, start each operator with a different `--cluster-name`. It goes into the branch name, and branches are force-pushed.

## CLI

The same core logic without an operator, for CI or a quick look:

```sh
# Which values key sets each container's resources?
go run ./cmd/resizeback detect -chart ./charts/shop -values values-prod.yaml

# Change one container.
go run ./cmd/resizeback set -chart ./charts/shop -values values-prod.yaml \
  -workload Deployment/api -container api -cpu 200m -memory 640Mi

# Apply a KRR result (`krr simple -f json`) to a checkout.
go run ./cmd/resizeback krr -f krr.json -path charts/shop -values values.yaml,values-prod.yaml -release shop
```

## The core package

Deciding, editing and verifying (the two `core` boxes in the diagram) live in [`core/`](core), which imports no Kubernetes client, CD tool, recommendation source or Git host. The operator and the CLI are two callers of it, and it can be used from other tools:

```go
src := core.Source{Root: "/path/to/checkout", Path: "charts/shop",
	Release: core.Release{Name: "shop"}, ValueFiles: []string{"values.yaml", "values-prod.yaml"}}

// What Git says the container gets now.
current, err := src.Current("Deployment", "api")

// Edit the file that sets it. Nothing is written unless re-rendering confirms the edit.
file, err := src.Apply(core.Container{Kind: "Deployment", Name: "api", Container: "api"},
	core.Changes{"requests.cpu": "200m"})
```

`core.Decide` turns a recommendation and a policy into such changes. `core.Detect` reports which Helm values key sets each container's resources.

## Development

```sh
make test       # unit and controller tests; needs git, no cluster
make generate   # after editing api/: deepcopy, CRDs, RBAC
make survey     # measure values key detection on public Helm charts
```

## Not supported yet

Flux, GitLab, Argo CD multi-source Applications, ApplicationSets and inline Helm values, charts pulled from a Helm repository, Kustomize overlays that have no patch for the container, CronJobs and init containers.

## Security notes

- The operator holds a Git credential with write access to contents and pull requests. Prefer a GitHub App installed only on the deployment repositories.
- Rendering runs Helm templates and Kustomize builds from the repositories it is pointed at, and downloads the chart dependencies and remote bases they name.
- Only `https://` repository URLs are accepted, and files are opened so that paths cannot leave the checkout.

## License

Apache 2.0. See [docs/architecture.md](docs/architecture.md), [CONTRIBUTING.md](CONTRIBUTING.md) and [ROADMAP.md](ROADMAP.md).
