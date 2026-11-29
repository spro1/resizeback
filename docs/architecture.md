# Architecture

resizeback turns resource recommendations into pull requests against the files that define a workload. This document describes how it is built: the parts, what happens in one run, how files are edited and verified, and where new CD tools and Git hosts plug in.

## The idea in one paragraph

In a GitOps setup the cluster follows Git, so a recommendation can only take effect by changing Git. The operator never changes a workload. It finds the file a container's `resources` come from, edits those values, proves by rendering that the edit does what was intended and nothing else, and opens a pull request. A person merges it, and the CD tool that is already there applies it.

## Overview

```mermaid
flowchart TD
    VPA["VerticalPodAutoscaler<br/>recommendation"] --> C
    POL["ResizePolicy<br/>what, how much, how often"] --> C
    RES["SourceResolver<br/>Argo CD (or written by hand)"] -->|creates| SB["SourceBinding<br/>repository, path, values files"]
    SB --> C["Policy controller"]
    C -->|decide, edit, verify| CORE["core package"]
    C -->|clone, commit, push| GIT["git CLI"]
    C -->|open or update| PR["Pull request"]
    C -->|records| PROP["ResizeProposal<br/>state of one workload's proposal"]
    PR -->|a person merges| CD["Existing CD tool applies it"]
```

## Parts and where they live

A recommendation becomes a pull request in five stages. Each stage is one place in the code.

| Stage | Code | Today |
| --- | --- | --- |
| 1. Recommendation source | `recommendation` in `internal/controller/policy_controller.go`; `krr` in `cmd/resizeback` | VPA status in the operator, KRR JSON in the CLI |
| 2. Policy | `core.Decide`, `core.Params` (`core/decide.go`) | minimum change, decrease caps, lower bounds, limit rules |
| 3. Manifest patcher | `core.Source` (`core/source.go`), `core.Apply`, `core.ApplyManifest` (`core/apply.go`), `core.Detect` (`core/detect.go`), `core.Set` (`core/edit.go`), `core.Render` (`core/render.go`) | Helm values, Kustomize, plain manifests |
| 4. CD adapter | `SourceResolver`, `ArgoCD` (`internal/controller/argocd.go`) | Argo CD single-source Applications, or a binding written by hand |
| 5. Git host | `github` (`internal/controller/github.go`), `repo` (`internal/controller/git.go`) | GitHub, with a token or a GitHub App |

Stages 2 and 3 are the `core` package. It imports no Kubernetes client, CD tool, recommendation source or Git host: its inputs are a directory on disk and maps of values. That is what lets the operator (`cmd/operator`) and the CLI (`cmd/resizeback`) share it, and what lets it run in CI without a cluster.

Interfaces are introduced when there are two implementations. Stage 4 has an interface because a second CD tool is planned and is the natural contribution boundary. Stages 1 and 5 are plain functions and a struct until a second source or host exists.

## Custom resources

API group `resizeback.io/v1alpha1`, all namespaced. Users normally write only the first.

| Resource | Written by | Holds |
| --- | --- | --- |
| `ResizePolicy` | the user | which workloads, thresholds and bounds, schedule, pull request options |
| `SourceBinding` | a resolver, or the user | for one workload: repository, revision, path, Helm release and values files, optional values keys |
| `ResizeProposal` | the controller | for one workload: the proposed changes, phase (`DryRun`, `PROpen`, `Merged`, `Closed`), pull request URL |

A `SourceBinding` is per workload because both failure ("the key must be given") and manual override happen per workload. Grouping into pull requests is done with the `resizeback.io/application` label that resolvers put on bindings, not by sharing bindings.

A binding without the `resizeback.io/discovered-by` label, or with the value `manual`, belongs to the user: it is never overwritten, and it wins over a discovered one for the same workload. A discovered one is updated when the CD side changes, keeping any values keys the user added.

Git credentials are not in the binding. They are Secrets in the operator's namespace, labeled `resizeback.io/git-credentials`, each with a URL prefix; the longest prefix that matches the repository on a path boundary wins. This avoids copying tokens into every namespace and works for bindings nobody wrote by hand.

## One run

The controller reconciles `ResizePolicy` objects. A policy runs when it is created, when its spec changes (`status.observedGeneration`), and on its cron schedule. One run, in `PolicyReconciler.run`:

1. **List** the namespace's Deployments, StatefulSets and DaemonSets that match the selector, and its VPAs, HPAs and SourceBindings.
2. For each workload, **read the recommendation** from the VPA that targets it. Skip the workload when there is none or the VPA is younger than `minObservationDays`.
3. **Find the binding**: the user's own, or ask each resolver in turn and create or update one. A workload that no CD tool manages and nobody bound is skipped silently.
4. **Plan** (`plan`):
   - If the workload's proposal has an open pull request, ask the Git host for its state. Merged and closed are recorded; a closed one snoozes the workload for `snoozeOnCloseDays`.
   - Clone the repository once per run and read the container's current resources **from Git**, by rendering. The cluster's values are not the baseline: the cluster may lag or drift.
   - `core.Decide` turns current values, recommendation and policy into field changes. Resources that an HPA scales on by utilization are passed as `skip`.
5. **Group** plans by repository, revision and branch name, then **publish** each group (`publish`): start the branch from the base, apply each workload's changes with `core.Source.Apply` as one commit, force-push, open the pull request or update the existing one, add labels. A workload whose edit cannot be verified is left out; the others in the group still go.
6. **Record** a `ResizeProposal` per workload and a `Ready` condition on each binding (`Resolved`, or `KeyRequired`, `Unsupported`, `NotManaged`, `Error` with the reason). A resolver's refusal is shown on the binding when one exists; for a workload that never got a binding it is counted in the policy's summary and logged.

With `spec.pullRequest.dryRun`, steps 1 to 5 run up to and including the verified edit in the local clone; nothing is pushed and proposals are recorded with phase `DryRun`.

### Branches and repeat runs

The branch name is a function of the inputs:

```
resizeback/[<cluster>/]<namespace>/<policy>/<group>[@<revision>]
```

`<group>` is `app-<application>`, `_all` or the binding name, depending on `groupBy`. The same workloads therefore always land in the same pull request, which is updated in place instead of duplicated. Branches are force-pushed, which is why everything that distinguishes two groups is in the name; the one thing the operator cannot know is which cluster it runs in, so two clusters proposing to one repository must be told apart with `--cluster-name`.

When a run produces the same content as the open pull request, nothing is pushed. A workload that was in the pull request and needs no change any more is taken out of it: the branch is rebuilt without it and its proposal stops saying it is open there. When nothing is left to propose, the operator closes the pull request, and does not count its own closing as a rejection. A dry-run proposal that no longer holds is deleted.

The Git and GitHub work of a run has a deadline of 30 minutes and HTTP calls one of a minute, so a stalled Git host cannot block later runs. When the inputs cannot even be listed, the run is retried with backoff instead of counting as done.

## Deciding (`core.Decide`)

For CPU and memory separately:

- Start from the recommended request, raised to the policy's lower bound.
- A container with a limit and no request is treated as requesting its limit, which is what Kubernetes does. The request is then written; the limit stays.
- Never go below the current request minus the decrease cap (CPU 50% and memory 25% by default; too little memory kills a pod, too little CPU slows it). A large reduction therefore takes several merged pull requests.
- Round up to whole millicores or mebibytes, and write whole cores and whole gibibytes as such (`2`, `3Gi`).
- Drop the change when it is smaller than `minChangePercent`.
- Limits are left alone by default, with two exceptions: a limit equal to its request moves with it, and a limit the new request would exceed is raised by the old ratio. With `limits.strategy: keepRatio`, limits always follow.

## Editing and verifying

The format is decided by what is in the binding's path: a `kustomization.yaml` means Kustomize, a `Chart.yaml` means Helm, anything else is plain manifests. The same rule holds for all three: edit, render again, and accept only if the render confirms it.

### The edit keeps the file as it was

`core.Set` does not re-serialize YAML. It parses the file to find the line and column of the value, then splices the new text into the original bytes. Comments, blank lines, indentation, quoting and key order survive, and a comment after the value stays in its column. After the splice both versions are parsed and compared: only the intended path may differ. Where the path crosses a list, the item is picked by its `name`, which is how a container is found in a manifest. Cases that cannot be edited this way with certainty are refused: adding a key inside a flow mapping, a value that is not a plain or quoted scalar on one line, a value that comes from an anchor.

### Helm: finding the values key

Nothing in a chart says which values key feeds which container. `core.Detect` finds out by experiment:

1. Collect candidates: every value in the merged values that looks like resources (a map with `requests` or `limits`, or an empty value named `resources`), plus every `.Values.<path>.resources` reference found in the template sources, for charts whose defaults mention the key only in a comment.
2. For each candidate, render the chart with a marker quantity in that key and see which containers receive it.
3. Accept a key for a container only when it is the single key that reaches it and it reaches no other container, apart from init containers of the same workload.

A key given in the binding (`spec.containers[].resourcesPath`) skips detection. The edit goes to the last values file, which has the highest precedence; a key that so far only exists in the chart's defaults is added there.

### Kustomize

Every YAML file under the overlay directory that mentions a container of that name, whether a patch or the resource itself, is a candidate. Files that the overlay's kustomization lists as patches are tried first, then the rest in name order. Each is edited in turn and the overlay is built again; the first edit after which the build shows the wanted values is kept, the others are reverted. Because the build decides, `namePrefix` and similar transformations need no special handling. Files outside the binding's path, such as a shared base, are not touched. When the overlay has no patch for the container, the result is `KeyRequired`.

### Plain manifests

The file under the path that defines the workload is edited at `spec.template.spec.containers[name].resources`, in whichever document of the file holds it. When two files define a workload of that kind and name, it is refused: which one is deployed cannot be known from the directory.

### What verification checks

After any edit, the source is rendered again and compared with the render before it (`checkResult` and its callers):

- the target container has exactly the wanted values;
- everything else in its `resources` is what it was, including resources other than CPU and memory (a values key can replace a chart default that carried more than the field being set);
- no other container's resources changed, and the same containers are rendered. "Other" means every pod template in the output, also kinds and containers that are never proposed for: Jobs, CronJobs, init containers;
- one exception: an init container of the same workload may change with the target, by exactly the same fields. Charts often size a container and its init containers with one key, and refusing that would leave such workloads without any way to be proposed for. The proposal and the pull request list the init container as changing too, marked `init:`, with a note that no recommendation covers it;
- no request exceeds its limit.

Helm values are read the way Helm reads them (YAML 1.1, where `no` and `off` are booleans), so the render that is checked is the render Helm would produce.

Any failure means no file is written and no pull request is opened for that workload. The project's rule is that one wrong pull request costs more trust than many skipped ones.

## Pull request lifecycle

```mermaid
stateDiagram-v2
    [*] --> DryRun: dryRun is set
    [*] --> PROpen: pull request opened
    DryRun --> PROpen: dryRun removed
    PROpen --> PROpen: new recommendation, same branch updated
    PROpen --> Merged: a person merges
    PROpen --> Closed: a person closes
    PROpen --> [*]: nothing left to propose, closed by the operator
    Merged --> PROpen: next run still sees a difference
    Closed --> PROpen: after snoozeOnCloseDays
```

The state of a pull request is always asked from the repository its URL names, also after a binding has moved.

Closing a pull request is how a person says no. The operator never merges. It closes a pull request only when there is nothing left in it to propose.

## Extension points

**A new CD tool** implements `SourceResolver`:

```go
type SourceResolver interface {
	Name() string
	// Resolve returns where the workload comes from, or ErrNotManaged.
	Resolve(ctx context.Context, w metav1.ObjectMeta) (*SourceLocation, error)
}
```

Its result is stored as a `SourceBinding`; everything after that is unaware of which tool produced it. Resolvers are enabled with `--resolvers`. [resolver.md](resolver.md) walks through writing one. The Argo CD resolver finds the Application from the tracking annotation on the workload, when that annotation names this workload, or from the `app.kubernetes.io/instance` label when the Application lists the workload among its resources (Helm puts the same label on its releases, so the label alone proves nothing). It reads repository, path, release name and values files from `spec.source`, and refuses Applications whose effective values are not all in files.

**A new source format** is added inside `core`, next to Helm and Kustomize in `Source.format`, `Source.render` and `Source.Apply`.

**A new Git host** needs the three calls the `github` struct has: `ensurePR`, `addLabels`, `state`. The interface will be extracted from them when the second host arrives.

**A new recommendation source** has to produce what `recommendation` returns: per container, a map of resource name to quantity.

## Security model

- **Cluster access is read-mostly.** The operator reads workloads, VPAs, HPAs and Argo CD Applications cluster-wide and Secrets in its own namespace only. It writes its own custom resources, events and its leader-election lease (`config/rbac/role.yaml`).
- **The Git credential is the sensitive part.** It can write contents and pull requests. A GitHub App installed only on deployment repositories is preferred; the operator then mints a one-hour installation token per run.
- **A namespace user can write a `SourceBinding`**, and so point the operator at any repository its credentials reach. What that buys them is limited to a pull request changing resource values, which still needs a reviewer.
- **Repository content is untrusted input.** Only `https://` URLs are accepted, which rules out local paths and transports such as `ext::`. Files the operator opens itself go through `os.Root`, so paths and symlinks cannot leave the checkout. Helm and Kustomize read with plain file access and follow links, so before either runs, a repository that contains a symbolic link to somewhere outside it is refused, and so is a chart with a `file://` dependency outside the repository. Otherwise a template could read any file the operator can and show it in a proposal.
- **Rendering fetches what the repository names**: chart dependencies and Kustomize remote bases. Whoever can write to a bound repository can make the operator contact hosts of their choice. An allow-list is on the roadmap.

## What it deliberately does not do

- Change workloads in the cluster, or merge its own pull requests.
- Guess. An unknown values key, an edit that cannot be verified or an unsupported layout produces a condition on the binding, not a pull request.
- Compute recommendations. That is the VPA recommender's job (or KRR's, in the CLI).
- Edit files outside the bound path.

Current gaps are listed under "Not supported yet" in the [README](../README.md) and planned in the [roadmap](../ROADMAP.md).
