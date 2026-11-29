# Writing a source resolver

A resolver teaches resizeback one CD tool. Given a workload in the cluster, it answers: which repository, which path, and for Helm which release and values files does this come from? Everything after that (deciding, editing, verifying, opening the pull request) is unaware of the tool.

This guide walks through the Argo CD resolver, [`internal/controller/argocd.go`](../internal/controller/argocd.go), which is about a hundred lines.

## The interface

```go
type SourceResolver interface {
	Name() string
	Resolve(ctx context.Context, workload metav1.ObjectMeta) (*SourceLocation, error)
}

type SourceLocation struct {
	Application string              // name of the CD application, for grouping pull requests
	Git         v1alpha1.GitSource  // repoURL, and revision: the branch pull requests target
	Path        string              // application directory in the repository
	Helm        *v1alpha1.HelmSource // release name and values files, when it is a chart
}
```

`Name` becomes the value of the `resizeback.io/discovered-by` label on the bindings the resolver produces, and the name used with `--resolvers`.

`Resolve` gets the workload's metadata, not the whole object: name, namespace, labels and annotations. That is what CD tools mark workloads with.

## What Resolve returns

There are exactly three outcomes, and choosing the right one matters more than anything else in a resolver.

| Outcome | Return | What happens |
| --- | --- | --- |
| The tool manages this workload and the source is usable | a `SourceLocation` | A `SourceBinding` is created or updated, and the workload is planned for |
| The tool does not manage this workload | `ErrNotManaged` | The next resolver is asked. If none claims it, the workload is skipped silently |
| The tool manages it, but in a way a file edit cannot serve | an error wrapping `core.ErrUnsupported` | The workload is counted as failed and the reason is shown, so the user knows why nothing is proposed |

`ErrNotManaged` also covers "the tool is not installed": the Argo CD resolver returns it when the Application CRD is missing, so the operator runs in clusters without Argo CD.

Any other error is a real failure (the API server did not answer) and is reported as such.

## Step 1: map the workload to its application

Be strict here. A wrong match points the operator at the wrong repository.

Argo CD marks what it manages in two ways, and the resolver trusts them differently:

- The tracking annotation `argocd.argoproj.io/tracking-id` has the form `<app>:<group>/<kind>:<namespace>/<name>`. It is believed only when it ends in this workload's own namespace and name, because an annotation can be copied onto anything.
- The label `app.kubernetes.io/instance` is also what Helm puts on every release. It is believed only when the Application lists the workload in `status.resources`.

Look for the same kind of evidence in your tool: a marker on the workload, confirmed from the application's side when the marker alone could be a coincidence.

## Step 2: refuse what a file edit cannot serve

The operator edits files in Git. Whenever the effective configuration is not fully in files, an edit may have no effect, or be overridden, and the pull request would be wrong. The Argo CD resolver refuses:

- multiple sources, and values files that come from another source;
- a chart pulled from a Helm repository (there is no chart directory to render);
- inline Helm values, parameters and file parameters;
- Kustomize patches written in the Application.

Each is returned as `fmt.Errorf("%w: ...", core.ErrUnsupported, ...)` with a message that names the Application and the reason. A user can still write a binding by hand for such a workload.

## Step 3: fill the location

- `Git.Revision` is used as the pull request's base branch. Pass through what the tool has; a tag or a commit is detected later and reported as unsupported.
- `Path` is the directory the tool deploys from. The format (Helm, Kustomize, plain manifests) is read from the directory's content, so the resolver does not state it.
- For Helm, `ReleaseName` must be the name the tool really uses, since workload names in the chart depend on it. Argo CD defaults it to the Application's name.
- `ValueFiles` are in the tool's order. Later files win, and the last one is edited.
- `Application` groups workloads into pull requests. Leave it empty if the tool has no such unit.

## Enabling it

Resolvers are built in `cmd/operator/main.go` from the `--resolvers` flag:

```go
case "argocd":
	r.Resolvers = append(r.Resolvers, controller.ArgoCD{Reader: mgr.GetAPIReader(), Namespace: *argoNS})
```

Use `mgr.GetAPIReader()`, the uncached reader. A cached client would start an informer for your tool's CRDs and fail in clusters where they are not installed.

The operator needs permission to read your tool's objects. Add a `+kubebuilder:rbac` marker next to the others in `internal/controller/policy_controller.go` and run `make generate`.

## Testing it

`internal/controller/controller_test.go` shows both levels:

- **The resolver alone**, against a fake client holding unstructured objects: `TestArgoCDUnsupported` (each refused layout), `TestArgoCDInstanceLabel` and `TestArgoCDTrackingIDOfAnotherWorkload` (matching rules).
- **End to end**, in `TestReconcile`: a fake cluster and a fake GitHub, with a real git repository, real edits and real render verification. Workloads tracked by an Application get bindings, and a pull request is pushed to a local remote.

A resolver should need no change in `core/` or in the policy controller. If yours does, open an issue first: the interface is probably missing something, and that is worth discussing before the code.
