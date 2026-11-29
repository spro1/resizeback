---
name: Bug or wrong proposal
about: Something failed, or a pull request the operator opened was wrong
labels: bug
---

**What happened, and what you expected**

**The source layout** (Helm values, Kustomize overlay or plain manifests; a minimal copy of the files helps most)

**The binding's condition and the policy's message**

```
kubectl get sourcebinding <name> -o jsonpath='{.status.conditions}'
kubectl get resizepolicy <name> -o jsonpath='{.status.message}'
```

**Version** (commit or image tag), and CD tool if any

<!-- A pull request that changed something it should not have is the most serious kind of bug here. Please include the diff. For security problems see SECURITY.md instead. -->
