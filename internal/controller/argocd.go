package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spro1/resizeback/api/v1alpha1"
	"github.com/spro1/resizeback/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrNotManaged means the resolver's CD tool does not manage the workload.
var ErrNotManaged = errors.New("not managed")

// SourceLocation is what a resolver finds. It is stored as a SourceBinding.
type SourceLocation struct {
	Application string // name of the CD application, for grouping pull requests
	Git         v1alpha1.GitSource
	Path        string
	Helm        *v1alpha1.HelmSource
}

// SourceResolver is the single extension point for supporting another CD tool.
type SourceResolver interface {
	Name() string
	// Resolve finds the CD application that manages the workload and returns where it
	// comes from, or ErrNotManaged.
	Resolve(ctx context.Context, workload metav1.ObjectMeta) (*SourceLocation, error)
}

// ArgoCD reads the source location from an Application's spec.source (single source only).
type ArgoCD struct {
	Reader    client.Reader
	Namespace string // where Applications live
}

func (ArgoCD) Name() string { return "argocd" }

func (a ArgoCD) Resolve(ctx context.Context, w metav1.ObjectMeta) (*SourceLocation, error) {
	// Tracking annotation "<app>:<group>/<kind>:<ns>/<name>" ("<ns>_<app>" for apps in other
	// namespaces), otherwise the instance label.
	ns, name := a.Namespace, w.Labels["app.kubernetes.io/instance"]
	byLabel := true
	// The annotation can be copied onto anything; believe it only when it names this workload.
	if id := w.Annotations["argocd.argoproj.io/tracking-id"]; strings.HasSuffix(id, ":"+w.Namespace+"/"+w.Name) {
		byLabel = false
		name, _, _ = strings.Cut(id, ":")
		if appNS, appName, ok := strings.Cut(name, "_"); ok {
			ns, name = appNS, appName
		}
	}
	if name == "" {
		return nil, ErrNotManaged
	}
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, app); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) { // no such app, or Argo CD is not installed
			return nil, ErrNotManaged
		}
		return nil, err
	}
	// The instance label is also what Helm puts on a release. Without the tracking annotation,
	// believe it only when the Application lists this workload among its resources.
	if byLabel {
		listed := false
		resources, _, _ := unstructured.NestedSlice(app.Object, "status", "resources")
		for _, r := range resources {
			m, _ := r.(map[string]any)
			listed = listed || (m["name"] == w.Name && m["namespace"] == w.Namespace && m["group"] == "apps")
		}
		if !listed {
			return nil, ErrNotManaged
		}
	}
	unsupported := func(what string) error {
		return fmt.Errorf("%w: Argo CD Application %s/%s uses %s", core.ErrUnsupported, ns, name, what)
	}
	if sources, _, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); len(sources) > 0 {
		return nil, unsupported("multiple sources")
	}
	src, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	str := func(path ...string) string { s, _, _ := unstructured.NestedString(src, path...); return s }
	if str("chart") != "" {
		return nil, unsupported("a chart from a Helm repository")
	}
	// Inline values override values files, so an edit to a file may not take effect.
	for _, inline := range []string{"parameters", "fileParameters", "values", "valuesObject"} {
		if v, found, _ := unstructured.NestedFieldNoCopy(src, "helm", inline); found && v != nil && v != "" {
			return nil, unsupported("inline helm." + inline)
		}
	}
	// Patches written in the Application are applied after the files, so a file edit may be overridden.
	if v, found, _ := unstructured.NestedFieldNoCopy(src, "kustomize", "patches"); found && v != nil {
		return nil, unsupported("inline kustomize.patches")
	}
	files, _, _ := unstructured.NestedStringSlice(src, "helm", "valueFiles")
	for _, f := range files {
		if strings.HasPrefix(f, "$") {
			return nil, unsupported("valueFiles from another source")
		}
	}
	release := str("helm", "releaseName")
	if release == "" {
		release = name
	}
	return &SourceLocation{
		Application: name,
		Git:         v1alpha1.GitSource{RepoURL: str("repoURL"), Revision: str("targetRevision")},
		Path:        str("path"),
		Helm:        &v1alpha1.HelmSource{ReleaseName: release, ValueFiles: files},
	}, nil
}
