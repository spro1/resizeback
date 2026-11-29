# Demo run

One run of the operator on 2026-11-29 against the three applications in [`demo/`](../demo), one per source format.
So that the pull requests would not land in this repository, each directory was pushed to a temporary private repository of its own (`spro1/resizeback-demo-helm`, `-kustomize`, `-plain`) with the directory as its root. Those repositories are gone, so the pull request links in the output below lead nowhere; the diffs and the body are reproduced here instead. Everything below is the real output of that run.

| Source | Format | Workloads | Result |
| --- | --- | --- | --- |
| `demo/helm` | Helm chart, two values files | Deployment `shop-api`, Deployment `shop-worker` | one pull request, two workloads |
| `demo/kustomize` | Kustomize overlay with `namePrefix` and a patch | Deployment `prod-web` | one pull request |
| `demo/plain` | Plain manifests | StatefulSet `cache`, DaemonSet `agent` | one pull request, two workloads |

## Setup

- kind, metrics-server, the VPA recommender (official chart, recommender only, `--pod-recommendation-min-memory-mb=32` so that small workloads are not all recommended 250Mi), and the operator built from this repository.
- The five workloads in one namespace, each with a VerticalPodAutoscaler in `Off` mode. Four are idle and over-provisioned on purpose. `shop-worker` burns CPU and is under-provisioned.
- One hand-written `SourceBinding` per workload. Bindings of the same repository carry the same `resizeback.io/application` label, so they share a pull request.
- One `ResizePolicy`: `config/samples/policy.yaml` with `minObservationDays: 0`.

The recommendations come from a few minutes of usage, not from the week a real policy would wait for.

## What VPA recommended

```
NAME          CPU    MEM
agent         25m    32Mi
cache         25m    32Mi
prod-web      25m    32Mi
shop-api      25m    32Mi
shop-worker   224m   32Mi
```

## Dry run first

With `spec.pullRequest.dryRun: true`, nothing was pushed:

```
NAME                                 SCHEDULE    LASTRUN   MESSAGE
resizepolicy.resizeback.io/default   0 9 * * 1   4s        5 workloads checked, 3 pull requests would be opened or updated (dry run), 0 failed

NAME                                       PHASE    PR
resizeproposal.resizeback.io/agent         DryRun
resizeproposal.resizeback.io/cache         DryRun
resizeproposal.resizeback.io/prod-web      DryRun
resizeproposal.resizeback.io/shop-api      DryRun
resizeproposal.resizeback.io/shop-worker   DryRun
```

## Then for real

After removing `dryRun`:

```
NAME                                 SCHEDULE    LASTRUN   MESSAGE
resizepolicy.resizeback.io/default   0 9 * * 1   15s       5 workloads checked, 3 pull requests opened or updated, 0 failed

NAME                                       PHASE    PR
resizeproposal.resizeback.io/agent         PROpen   https://github.com/spro1/resizeback-demo-plain/pull/1
resizeproposal.resizeback.io/cache         PROpen   https://github.com/spro1/resizeback-demo-plain/pull/1
resizeproposal.resizeback.io/prod-web      PROpen   https://github.com/spro1/resizeback-demo-kustomize/pull/1
resizeproposal.resizeback.io/shop-api      PROpen   https://github.com/spro1/resizeback-demo-helm/pull/1
resizeproposal.resizeback.io/shop-worker   PROpen   https://github.com/spro1/resizeback-demo-helm/pull/1
```

| Workload | Field | In Git | Recommended | Proposed | Why not the recommendation |
| --- | --- | --- | --- | --- | --- |
| shop-api | requests.cpu | 500m | 25m | 250m | one decrease is capped at 50% |
| shop-api | requests.memory | 512Mi | 32Mi | 384Mi | one memory decrease is capped at 25% |
| shop-worker | requests.cpu | 50m | 224m | 224m | |
| shop-worker | requests.memory | 64Mi | 32Mi | unchanged | 64Mi is the policy's minimum |
| prod-web | requests.cpu | 400m | 25m | 200m | 50% cap |
| prod-web | requests.memory | 400Mi | 32Mi | 300Mi | 25% cap |
| cache | requests.cpu | 250m | 25m | 125m | 50% cap |
| cache | requests.memory | 256Mi | 32Mi | 192Mi | 25% cap |
| agent | requests.cpu | 100m | 25m | 50m | 50% cap, and 50m is the policy's minimum |
| agent | requests.memory | 128Mi | 32Mi | 96Mi | 25% cap |

Limits were left alone (`limits.strategy: requestsOnly`).

## The diffs

Helm: the last values file is edited, the comments stay.

```diff
--- a/charts/shop/values-prod.yaml
+++ b/charts/shop/values-prod.yaml
@@ -3,8 +3,8 @@ api:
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
@@ -12,5 +12,5 @@ api:
 worker:
   resources:
     requests:
-      cpu: 50m       # a guess
+      cpu: 224m       # a guess
       memory: 64Mi
```

Kustomize: the workload is `prod-web` in the cluster and `web` in the files. The patch that sets its resources is found by building the overlay.

```diff
--- a/overlays/prod/resources.yaml
+++ b/overlays/prod/resources.yaml
@@ -11,5 +11,5 @@ spec:
         - name: web
           resources:
             requests:
-              cpu: 400m       # copied from another service
-              memory: 400Mi
+              cpu: 200m       # copied from another service
+              memory: 300Mi
```

Plain manifests: two files in one pull request, one of them in flow style inside a multi-document file.

```diff
--- a/manifests/agent.yaml
+++ b/manifests/agent.yaml
@@ -15,5 +15,5 @@ spec:
           command: [sleep, infinity]
           resources:
             requests:
-              cpu: 100m
-              memory: 128Mi
+              cpu: 50m
+              memory: 96Mi
--- a/manifests/cache.yaml
+++ b/manifests/cache.yaml
@@ -25,5 +25,5 @@ spec:
         - name: redis
           image: redis:8-alpine
           resources:
-            requests: {cpu: 250m, memory: 256Mi}   # flow style on purpose
+            requests: {cpu: 125m, memory: 192Mi}   # flow style on purpose
             limits: {memory: 512Mi}
```

## The pull request body

From the Helm repository. Later versions add a line with the total across the workload's pods.

> Proposed resource changes, based on VerticalPodAutoscaler target recommendations.
>
> ### `Deployment/shop-api` in `demo`
>
> Source of the recommendation: VerticalPodAutoscaler `shop-api`.
>
> | Container | Field | Current | Proposed |
> | --- | --- | --- | --- |
> | api | requests.cpu | 500m | 250m |
> | api | requests.memory | 512Mi | 384Mi |
>
> ### `Deployment/shop-worker` in `demo`
>
> Source of the recommendation: VerticalPodAutoscaler `shop-worker`.
>
> | Container | Field | Current | Proposed |
> | --- | --- | --- | --- |
> | worker | requests.cpu | 50m | 224m |
>
> Nothing changes in the cluster until this is merged and your CD tool syncs it. Close this pull request to reject the proposal; it will not be proposed again during the snooze period.

## Not shown here

This run used hand-written bindings. Argo CD creating the bindings, and what happens after a pull request is merged or closed, were checked in a separate run and are described in [architecture.md](architecture.md).
