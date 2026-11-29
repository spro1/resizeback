# Using resizeback

How to install the operator, give it access to a repository, write a policy and read the results. For how it works inside, see [architecture.md](architecture.md).

## What you need

- A cluster with the VPA recommender installed. The admission controller and the updater are not needed.
- A `VerticalPodAutoscaler` for each workload you want proposals for. `updateMode: "Off"` is enough: the operator only reads the recommendation.
- The workload's manifests in a GitHub repository, as a Helm chart with values files, a Kustomize overlay, or plain manifests.

## Install

From a checkout of the release tag:

```sh
kubectl apply -f config/crd -f config/manager.yaml -f config/rbac
kubectl -n resizeback-system set image deployment/resizeback operator=ghcr.io/spro1/resizeback:v0.1.1
```

Images are built for amd64 and arm64. To run your own build instead, `docker build -t <your-registry>/resizeback:<tag> .` and set that image the same way.

This creates the `resizeback-system` namespace, three CRDs, and a Deployment that can read workloads and autoscalers cluster-wide. It cannot change them.

### Verifying a release

Releases after v0.1.1 are signed with [cosign](https://docs.sigstore.dev/cosign/system_config/installation/), keyless, by the release workflow of this repository. The image also carries an SBOM and build provenance.

```sh
TAG=<a release tag after v0.1.1>
cosign verify ghcr.io/spro1/resizeback:$TAG \
  --certificate-identity "https://github.com/spro1/resizeback/.github/workflows/release.yaml@refs/tags/$TAG" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# The CLI binaries: verify the checksum file, then the binary against it.
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity "https://github.com/spro1/resizeback/.github/workflows/release.yaml@refs/tags/$TAG" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt
```

The release workflow runs these two `cosign` commands itself and stops if they fail.

Operator flags, set in `config/manager.yaml`:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--resolvers` | `argocd` | CD tools to ask where a workload comes from, comma separated. Empty: only bindings written by hand |
| `--argocd-namespace` | `argocd` | Where Argo CD Applications live |
| `--cluster-name` | empty | Goes into branch names (`resizeback/[<cluster>/]<namespace>/<policy>/<group>[@<revision>]`). Set a different one per cluster when several clusters propose to the same repository; branches are force-pushed |
| `--github-api-url` | derived from the repository host | For GitHub Enterprise Server behind an unusual URL |
| `--leader-elect` | off (on in the manifest) | Needed with more than one replica |

## Give it access to the repository

Credentials are Secrets in the operator's namespace with the label `resizeback.io/git-credentials: "true"`. Each has a `url` prefix; for a repository, the Secret with the longest matching prefix is used. One Secret can therefore cover an organization, and another can override it for one repository.

The credential needs write access to **contents** and **pull requests**, nothing else.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: git-acme
  namespace: resizeback-system
  labels:
    resizeback.io/git-credentials: "true"
stringData:
  url: https://github.com/acme
  token: <fine-grained personal access token>
```

A GitHub App is the better choice for anything long-lived: it can be installed on the deployment repositories only, and the operator mints a one-hour token per run. Replace `token` with:

```yaml
  githubAppID: "123456"
  githubAppInstallationID: "7890123"
  githubAppPrivateKey: |
    -----BEGIN RSA PRIVATE KEY-----
    ...
```

Public repositories can be read without any Secret, which is enough for a dry run.

## Write a policy

A `ResizePolicy` covers the workloads of its own namespace. Everything except `schedule` is optional.

```yaml
apiVersion: resizeback.io/v1alpha1
kind: ResizePolicy
metadata:
  name: default
  namespace: shop
spec:
  selector: {}                     # label selector; empty means every workload in the namespace
  schedule: "0 9 * * 1"            # cron. It also runs when created and when the spec changes
  thresholds:
    minChangePercent: 15           # ignore smaller changes
    maxDecreasePercent: 50         # cap on one CPU decrease
    maxMemoryDecreasePercent: 25   # cap on one memory decrease
    minObservationDays: 7          # skip workloads whose VPA is younger
  bounds:
    cpu: {min: 50m}                # never propose less
    memory: {min: 64Mi}
  limits:
    strategy: requestsOnly         # or keepRatio
  pullRequest:
    dryRun: true                   # start here
    groupBy: application           # application | namespace | workload
    labels: [right-sizing]         # must already exist in the repository
    snoozeOnCloseDays: 30          # closing a pull request means no
```

The values shown are the defaults, except `bounds`, `labels` and `dryRun`, which default to none and off.

**Start with `dryRun: true`.** Nothing is pushed; `kubectl get resizeproposal` shows what would be proposed. Remove it when the proposals look right.

**Decreases are stepwise.** A workload that could go from 500m to 25m is proposed 250m first. After that is merged and has run for a while, the next run proposes the next step. This is deliberate: each step is observed before the next.

**Limits** are left alone with `requestsOnly`, with two exceptions: a limit equal to its request moves with it, and a limit the new request would exceed is raised. `keepRatio` always scales limits with requests.

**One policy per workload.** Two policies whose selectors overlap would each open a pull request for the same workload.

**An HPA on CPU utilization** makes the operator leave that workload's CPU request alone, because changing the request changes when the HPA scales. The same holds for memory.

## Tell it where a workload comes from

With Argo CD, you usually do nothing. The operator finds the Application that manages a workload and creates a `SourceBinding` from its `spec.source`. When the Application is deleted, the binding is no longer used. Supported: one source, a chart or directory in a Git repository, values in files.

Otherwise, or when detection gets it wrong, write the binding yourself. A binding without the `resizeback.io/discovered-by` label is yours: it is never overwritten, and it wins over a discovered one for the same workload.

```yaml
apiVersion: resizeback.io/v1alpha1
kind: SourceBinding
metadata:
  name: api
  namespace: shop
  labels:
    resizeback.io/application: shop     # optional: bindings with the same value share a pull request
spec:
  targetRef: {kind: Deployment, name: api}
  git:
    repoURL: https://github.com/acme/deploy
    revision: main                      # the pull request's base branch; empty means the default branch
  path: charts/shop                     # Chart.yaml: Helm. kustomization.yaml: Kustomize. Otherwise plain manifests
  helm:
    releaseName: shop                   # must match the real release: workload names depend on it
    valueFiles: [values.yaml, values-prod.yaml]   # relative to path, later wins, the last one is edited
  containers:                           # optional: name the values key instead of detecting it
    - name: api
      resourcesPath: api.resources
```

For Kustomize, `path` is the overlay directory. A file under it has to set the container's resources, usually a patch; that file is what gets edited. A shared base outside the directory is never touched. For plain manifests, `path` is the directory holding the file.

## Read the results

```sh
kubectl get resizepolicy,sourcebinding,resizeproposal -n shop
```

`ResizePolicy` shows when it last ran and a one-line summary: workloads checked, pull requests opened or updated, failures.

The pull request's body lists each container's current and proposed values, and what the change adds up to across the workload's pods.

`ResizeProposal`, one per workload, holds the proposed changes and where they stand:

| Phase | Meaning |
| --- | --- |
| `DryRun` | Would be proposed. Nothing was pushed |
| `PROpen` | In an open pull request. Later runs update that pull request |
| `Merged` | Merged. The next run proposes again if there is still a difference |
| (empty) | Was in a pull request and is not any more: the recommendation came to match Git, or its edit failed this time |
| `Closed` | Closed by a person without merging. No new proposal for `snoozeOnCloseDays` |

`SourceBinding` has a `Ready` condition. When it is false, the reason says what to do. (A workload that Argo CD manages in a way that is not supported has no binding yet to carry the reason; it is counted as failed in the policy's summary and explained in the operator's log.)

| Reason | Meaning | What to do |
| --- | --- | --- |
| `KeyRequired` | The place that sets the container's resources could not be determined with certainty: no Helm values key reaches only this container, the Kustomize overlay has no patch for it, or two manifest files define the workload | Name the key in `spec.containers`, add a patch to the overlay, or point `path` at the directory of one environment |
| `Unsupported` | The layout is not handled: multiple sources, a chart from a Helm repository, inline Helm values or Kustomize patches, a revision that is not a branch, a non-`https` URL, a chart with a symbolic link out of the repository | Write a binding by hand that points at the files, if they are in Git |
| `NotManaged` | The binding was discovered through a CD tool, and no application manages the workload any more | Delete the binding, or write one by hand |
| `Error` | Anything else; the message has the details. Common: the edit would change something besides the wanted values (another workload's container or a Job fed by the same values key, or the container's own limits), or a request would exceed its limit | Often fixed by writing the container's full resources in the edited file, or by giving the container its own values key |

When nothing in a pull request is recommended any more, the operator closes it. A `DryRun` proposal that no longer holds is deleted.

A container named `init:<name>` in a proposal is an init container sized by the same setting as a regular container of the workload. It changes because the setting is shared, not because anything was recommended for it, so check that it still has enough.

A workload with no proposal and no failing binding was skipped on purpose: it has no VPA recommendation yet, its VPA is younger than `minObservationDays`, the change is below `minChangePercent`, or nothing manages it and nobody wrote a binding.

## Metrics

The operator serves Prometheus metrics on port 8080, next to controller-runtime's own.

| Metric | Meaning |
| --- | --- |
| `resizeback_policy_runs_total` | Policy runs that evaluated their workloads |
| `resizeback_pull_requests_total` | Pull requests opened or updated. Dry runs are not counted |
| `resizeback_workload_failures_total{reason}` | Workloads that could not be proposed for, by reason (`KeyRequired`, `Unsupported`, `Error`) |

A rising `KeyRequired` count means bindings are waiting for you to name a values key or add a patch.

## Without the operator: the CLI

The same logic runs on a checkout, for CI or a quick look. Binaries for Linux and macOS are attached to each [release](https://github.com/spro1/resizeback/releases); or build it with `go build ./cmd/resizeback`.

```sh
# Which Helm values key sets each container's resources?
resizeback detect -chart demo/helm/charts/shop -values demo/helm/charts/shop/values-prod.yaml -release shop

# Change one container and verify by rendering.
resizeback set -chart demo/helm/charts/shop -values demo/helm/charts/shop/values-prod.yaml -release shop \
  -workload Deployment/shop-api -container api -cpu 200m -memory 640Mi

# Apply a KRR result to a checkout. Works for Helm, Kustomize and plain manifests.
krr simple -f json > krr.json
resizeback krr -f krr.json -namespace shop -repo . -path demo/helm/charts/shop \
  -values values.yaml,values-prod.yaml -release shop
```

Workload names in a chart depend on the release name, so pass the real one with `-release`.

`krr` applies the same thresholds as a policy (`-min-change`, `-max-decrease`, `-max-memory-decrease`) and leaves the edited files in the working tree for you to commit. A source describes one namespace: pass `-namespace` when the KRR result covers several.

## Not supported yet

- CD tools other than Argo CD (Flux is planned), and Git hosts other than GitHub
- Argo CD: multi-source Applications, ApplicationSets, inline Helm values, charts pulled from a Helm repository
- Kustomize overlays where no file under the overlay directory sets the container's resources (a patch is not created for you)
- CronJobs and init containers

See the [roadmap](../ROADMAP.md).
