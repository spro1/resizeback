# Demo sources

Three small applications, one per source format the operator can edit. They are sized wrong on purpose.

| Directory | Format | Workloads |
| --- | --- | --- |
| `helm/charts/shop` | Helm chart with `values.yaml` and `values-prod.yaml` | Deployment `shop-api` (idle, over-provisioned), Deployment `shop-worker` (busy, under-provisioned) |
| `kustomize/overlays/prod` | Kustomize overlay with `namePrefix` and a patch | Deployment `prod-web` |
| `plain/manifests` | Plain manifests | StatefulSet `cache`, DaemonSet `agent` |

The README's five-minute demo uses the Kustomize one. [docs/demo.md](../docs/demo.md) records a run on all three, with the pull requests it opened.

Deploy them yourself:

```sh
helm template shop demo/helm/charts/shop -f demo/helm/charts/shop/values.yaml -f demo/helm/charts/shop/values-prod.yaml | kubectl apply -f -
kubectl apply -k demo/kustomize/overlays/prod
kubectl apply -f demo/plain/manifests
```
