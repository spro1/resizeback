package core

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestSet(t *testing.T) {
	for _, tc := range []struct{ name, src, path, val, want string }{
		// Non-ASCII comments on purpose: positions must survive multi-byte text.
		{"existing value keeps comments and blank lines",
			"# 머리말\napi:\n  resources:\n    requests:\n      cpu: 500m   # 넉넉히\n\n      memory: 1Gi\nother: 1\n",
			"api.resources.requests.cpu", "200m",
			"# 머리말\napi:\n  resources:\n    requests:\n      cpu: 200m   # 넉넉히\n\n      memory: 1Gi\nother: 1\n"},
		{"quotes are kept", "r:\n  cpu: \"500m\"\n", "r.cpu", "200m", "r:\n  cpu: \"200m\"\n"},
		{"existing value in a flow mapping", "r: {cpu: 500m, memory: 1Gi}\n", "r.cpu", "200m", "r: {cpu: 200m, memory: 1Gi}\n"},
		{"sibling key is added",
			"api:\n  resources:\n    requests:\n      cpu: 500m\n  image: x\n",
			"api.resources.requests.memory", "64Mi",
			"api:\n  resources:\n    requests:\n      cpu: 500m\n      memory: 64Mi\n  image: x\n"},
		{"empty mapping is filled", "api:\n  resources: {} # default\n  image: x\n", "api.resources.requests.cpu", "200m",
			"api:\n  resources: # default\n    requests:\n      cpu: 200m\n  image: x\n"},
		{"key without a value is filled", "api:\n  resources:\nb: 1\n", "api.resources.requests.cpu", "200m",
			"api:\n  resources:\n    requests:\n      cpu: 200m\nb: 1\n"},
		{"missing ancestors, added after a list value", "api:\n  args:\n  - a\n  - b\n\n# end\nb: 1\n", "api.resources.requests.cpu", "200m",
			"api:\n  args:\n  - a\n  - b\n  resources:\n    requests:\n      cpu: 200m\n\n# end\nb: 1\n"},
		{"empty file", "", "api.resources.requests.cpu", "200m", "api:\n  resources:\n    requests:\n      cpu: 200m\n"},
		{"file without a trailing newline", "a: 1", "b.c", "2", "a: 1\nb:\n  c: 2\n"},
	} {
		got, err := Set([]byte(tc.src), strings.Split(tc.path, "."), tc.val)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if string(got) != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	// When it is not certain, it does not edit.
	for _, src := range []string{
		"r: {cpu: 500m}\n",           // adding a key to a flow mapping
		"base: &b {cpu: 1}\nr: *b\n", // alias to an anchor
		"r:\n  - cpu: 1\n",           // a list without names
	} {
		if got, err := Set([]byte(src), []string{"r", "memory"}, "1Gi"); err == nil {
			t.Errorf("%q: should fail, got %q", src, got)
		}
	}
}

func TestDetect(t *testing.T) {
	found, err := Detect("testdata/chart", nil, Release{})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 8 {
		t.Fatalf("want 8 containers, got %v", found)
	}
	if f := found[Container{"Deployment", "operator", "operator"}]; !f.OK() || strings.Join(f.Key, ".") != "resources.operator" {
		t.Errorf("operator: %+v", f)
	}
	// a key that is only a comment in values but is referenced by the template
	if f := found[Container{"DaemonSet", "agent", "agent"}]; !f.OK() || strings.Join(f.Key, ".") != "agent.resources" {
		t.Errorf("agent: %+v", f)
	}
	api := found[Container{"Deployment", "api", "api"}]
	if !api.OK() || strings.Join(api.Key, ".") != "api.resources" {
		t.Errorf("api: %+v", api)
	}
	if f := found[Container{"Deployment", "api", "fixed"}]; f.Key != nil {
		t.Errorf("a hard-coded container got a key: %+v", f)
	}
	if f := found[Container{"StatefulSet", "worker-a", "worker"}]; f.OK() || len(f.Shared) != 1 {
		t.Errorf("a shared key must not be adopted: %+v", f)
	}
}

func TestApply(t *testing.T) {
	// The per-environment values file does not have the key yet.
	src := []byte("# prod\napi:\n  replicas: 3\n")
	api := Container{"Deployment", "api", "api"}
	apply := func(ct Container, ch Changes) ([]byte, error) {
		return Apply("testdata/chart", nil, src, Release{}, ct, nil, ch)
	}
	got, err := apply(api, Changes{"requests.cpu": "200m", "limits.memory": "3Gi"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "# prod\napi:\n  replicas: 3\n  resources:\n    limits:\n      memory: 3Gi\n    requests:\n      cpu: 200m\n"; string(got) != want {
		t.Errorf("got %q", got)
	}
	for name, tc := range map[string]struct {
		ct Container
		ch Changes
	}{
		"shared key":        {Container{"StatefulSet", "worker-a", "worker"}, Changes{"requests.cpu": "1"}},
		"no key":            {Container{"Deployment", "api", "fixed"}, Changes{"requests.cpu": "1"}},
		"above the limit":   {api, Changes{"requests.memory": "4Gi"}},
		"bad quantity":      {api, Changes{"requests.cpu": "abc"}},
		"bad field":         {api, Changes{"requests.gpu": "1"}},
		"unknown container": {Container{"Deployment", "api", "nope"}, Changes{"requests.cpu": "1"}},
	} {
		if _, err := apply(tc.ct, tc.ch); err == nil {
			t.Errorf("%s: should fail", name)
		}
	}
	// A key given by hand skips detection but is still verified by rendering.
	// Found in a real repository: the chart default carries requests and limits, so writing
	// only requests to the values file would silently drop the limits.
	if _, err := apply(Container{"Deployment", "proxy", "proxy"}, Changes{"requests.cpu": "100m"}); err == nil || !strings.Contains(err.Error(), "limits.cpu") {
		t.Errorf("dropping a default limit must be refused, got %v", err)
	}
	if _, err := Apply("testdata/chart", nil, src, Release{}, api, []string{"sidecar", "resources"}, Changes{"requests.cpu": "1"}); err == nil {
		t.Error("a wrong key must be caught by render verification")
	}
}

const manifest = `apiVersion: v1
kind: Service
metadata:
  name: api
---
# the deployment
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: sidecar
          image: envoy
        - name: api
          image: api   # main
          resources:
            requests:
              cpu: 500m
            limits:
              cpu: "1"
      volumes: []
`

func TestApplyManifest(t *testing.T) {
	api := Container{"Deployment", "api", "api"}
	got, err := ApplyManifest([]byte(manifest), api, Changes{"requests.cpu": "200m", "requests.memory": "64Mi"})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(manifest, "cpu: 500m\n", "cpu: 200m\n              memory: 64Mi\n", 1)
	if string(got) != want {
		t.Errorf("got:\n%s", got)
	}
	// a container with no resources at all
	got, err = ApplyManifest([]byte(manifest), Container{"Deployment", "api", "sidecar"}, Changes{"requests.cpu": "50m"})
	if err != nil {
		t.Fatal(err)
	}
	want = strings.Replace(manifest, "image: envoy\n", "image: envoy\n          resources:\n            requests:\n              cpu: 50m\n", 1)
	if string(got) != want {
		t.Errorf("got:\n%s", got)
	}
	if _, err := ApplyManifest([]byte(manifest), api, Changes{"requests.cpu": "2"}); err == nil {
		t.Error("exceeding the limit should fail")
	}
	if _, err := ApplyManifest([]byte(manifest), Container{"Deployment", "nope", "api"}, Changes{"requests.cpu": "1"}); err == nil {
		t.Error("an unknown workload should fail")
	}
}

func TestSource(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "charts/shop"), os.DirFS("testdata/chart")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "charts/shop/values-prod.yaml"), []byte("api:\n  resources:\n    requests:\n      cpu: 800m # prod\n"), 0o644)
	os.MkdirAll(filepath.Join(root, "plain"), 0o755)
	os.WriteFile(filepath.Join(root, "plain/app.yaml"), []byte(manifest), 0o644)

	helm := Source{Root: root, Path: "charts/shop", Release: Release{Name: "shop"}, ValueFiles: []string{"values.yaml", "values-prod.yaml"}}
	cur, err := helm.Current("Deployment", "api")
	if err != nil {
		t.Fatal(err)
	}
	// cpu comes from the prod file, memory from the layer below.
	if cpu, mem := dig(cur["api"], "requests", "cpu"), dig(cur["api"], "requests", "memory"); cpu != "800m" || mem != "1Gi" {
		t.Errorf("current: %v", cur["api"])
	}
	file, err := helm.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"})
	if err != nil || file != "charts/shop/values-prod.yaml" {
		t.Fatal(file, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, file)); string(got) != "api:\n  resources:\n    requests:\n      cpu: 300m # prod\n" {
		t.Errorf("got %q", got)
	}

	plain := Source{Root: root, Path: "plain"}
	if file, err := plain.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"}); err != nil || file != "plain/app.yaml" {
		t.Fatal(file, err)
	}

	// A path that leaves the repository is neither read nor written.
	outside := filepath.Join(t.TempDir(), "values.yaml")
	os.WriteFile(outside, []byte("api: {}\n"), 0o644)
	rel, _ := filepath.Rel(filepath.Join(root, "charts/shop"), outside)
	evil := Source{Root: root, Path: "charts/shop", ValueFiles: []string{rel}}
	if _, err := evil.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"}); err == nil {
		t.Error("a values file outside the repository must be refused")
	}
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKustomize(t *testing.T) {
	root := t.TempDir()
	patch := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\nspec:\n  template:\n    spec:\n      containers:\n        - name: api\n          resources:\n            requests:\n              cpu: 800m # prod\n"
	write(t, root, map[string]string{
		"base/kustomization.yaml":          "resources: [app.yaml]\n",
		"base/app.yaml":                    manifest,
		"overlays/prod/kustomization.yaml": "namePrefix: prod-\nresources: [../../base]\npatches:\n  - path: api-patch.yaml\n",
		"overlays/prod/api-patch.yaml":     patch,
		// An overlay with no patch for the container: the base is shared, so it must not be edited.
		"overlays/dev/kustomization.yaml": "resources: [../../base]\n",
	})
	prod := Source{Root: root, Path: "overlays/prod"}
	api := Container{"Deployment", "prod-api", "api"} // the cluster sees the prefixed name
	cur, err := prod.Current("Deployment", "prod-api")
	if err != nil {
		t.Fatal(err)
	}
	if cpu := dig(cur["api"], "requests", "cpu"); cpu != "800m" {
		t.Errorf("current: %v", cur["api"])
	}
	file, err := prod.Apply(api, Changes{"requests.cpu": "300m", "requests.memory": "64Mi"})
	if err != nil || file != "overlays/prod/api-patch.yaml" {
		t.Fatal(file, err)
	}
	want := strings.Replace(patch, "cpu: 800m # prod\n", "cpu: 300m # prod\n              memory: 64Mi\n", 1)
	if got, _ := os.ReadFile(filepath.Join(root, file)); string(got) != want {
		t.Errorf("patch:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "base/app.yaml")); string(got) != manifest {
		t.Error("base was edited")
	}
	dev := Source{Root: root, Path: "overlays/dev"}
	if _, err := dev.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"}); !errors.Is(err, ErrKeyRequired) {
		t.Errorf("overlay without a patch: %v", err)
	}
	// A kustomization that lists the manifest itself is edited in place.
	base := Source{Root: root, Path: "base"}
	if file, err := base.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"}); err != nil || file != "base/app.yaml" {
		t.Error(file, err)
	}
}

func TestChartDependencies(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "lib"), os.DirFS("testdata/chart")); err != nil {
		t.Fatal(err)
	}
	write(t, root, map[string]string{
		// The dependency is declared but not vendored under charts/.
		"app/Chart.yaml":  "apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n  - name: shop\n    version: 0.1.0\n    repository: file://../lib\n",
		"app/values.yaml": "shop:\n  api:\n    resources:\n      requests:\n        cpu: 700m\n",
	})
	src := Source{Root: root, Path: "app"}
	cur, err := src.Current("Deployment", "api")
	if err != nil {
		t.Fatal(err)
	}
	if cpu := dig(cur["api"], "requests", "cpu"); cpu != "700m" {
		t.Errorf("current: %v", cur["api"])
	}
	if _, err := src.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "300m"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "app/values.yaml")); !strings.Contains(string(got), "cpu: 300m") {
		t.Errorf("values: %s", got)
	}
}

func TestDecide(t *testing.T) {
	q := func(cpu, mem string) map[string]resource.Quantity {
		out := map[string]resource.Quantity{}
		if cpu != "" {
			out["cpu"] = resource.MustParse(cpu)
		}
		if mem != "" {
			out["memory"] = resource.MustParse(mem)
		}
		return out
	}
	res := func(req, lim map[string]any) map[string]any {
		out := map[string]any{}
		if req != nil {
			out["requests"] = req
		}
		if lim != nil {
			out["limits"] = lim
		}
		return out
	}
	cpu := func(v string) map[string]any { return map[string]any{"cpu": v} }
	p := Params{MinChange: 15, MaxDecrease: 50, MaxMemoryDecrease: 25}
	min := resource.MustParse("50m")
	for name, tc := range map[string]struct {
		cur  map[string]any
		rec  map[string]resource.Quantity
		skip map[string]bool
		p    Params
		want Changes
	}{
		"decrease":                  {res(cpu("500m"), nil), q("300m", ""), nil, p, Changes{"requests.cpu": "300m"}},
		"decrease is capped":        {res(cpu("500m"), nil), q("100m", ""), nil, p, Changes{"requests.cpu": "250m"}},
		"memory is capped tighter":  {res(map[string]any{"memory": "1Gi"}, nil), q("", "100Mi"), nil, p, Changes{"requests.memory": "768Mi"}},
		"small change is ignored":   {res(cpu("500m"), nil), q("450m", ""), nil, p, Changes{}},
		"lower bound":               {res(cpu("200m"), nil), q("10m", ""), nil, Params{MinChange: 15, MaxDecrease: 100, Min: map[string]*resource.Quantity{"cpu": &min}}, Changes{"requests.cpu": "50m"}},
		"no request yet":            {res(nil, nil), q("120m", "100M"), nil, p, Changes{"requests.cpu": "120m", "requests.memory": "96Mi"}},
		"limit stays":               {res(cpu("500m"), cpu("1")), q("300m", ""), nil, p, Changes{"requests.cpu": "300m"}},
		"equal limit moves along":   {res(cpu("500m"), cpu("500m")), q("300m", ""), nil, p, Changes{"requests.cpu": "300m", "limits.cpu": "300m"}},
		"request above limit":       {res(cpu("500m"), cpu("1")), q("2", ""), nil, p, Changes{"requests.cpu": "2000m", "limits.cpu": "4000m"}},
		"keepRatio":                 {res(cpu("500m"), cpu("1")), q("300m", ""), nil, Params{MinChange: 15, MaxDecrease: 50, KeepRatio: true}, Changes{"requests.cpu": "300m", "limits.cpu": "600m"}},
		"resource an HPA scales on": {res(cpu("500m"), nil), q("300m", ""), map[string]bool{"cpu": true}, p, Changes{}},
	} {
		if got := Decide(tc.cur, tc.rec, tc.skip, tc.p); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
