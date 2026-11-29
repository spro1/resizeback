package core

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

const deployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: api
          resources:
            requests:
              cpu: CPU
`

// A chart is read with plain file access, so a link out of the repository must stop it
// before a template can read the target with .Files.Get.
func TestChartSymlinkOutOfRepository(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("123m"), 0o600)
	repo := t.TempDir()
	write(t, repo, map[string]string{
		"chart/Chart.yaml":            "apiVersion: v2\nname: c\nversion: 0.1.0\n",
		"chart/values.yaml":           "{}\n",
		"chart/templates/deploy.yaml": strings.Replace(deployment, "CPU", `{{ .Files.Get "tok" }}`, 1),
	})
	src := Source{Root: repo, Path: "chart"}
	if err := os.Symlink(outside, filepath.Join(repo, "chart", "tok")); err != nil {
		t.Skip("cannot create symlinks here")
	}
	if _, err := src.Current("Deployment", "api"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("link out of the repository: %v", err)
	}
	// A link that stays inside the repository is fine.
	os.Remove(filepath.Join(repo, "chart", "tok"))
	write(t, repo, map[string]string{"shared": "250m"})
	os.Symlink(filepath.Join(repo, "shared"), filepath.Join(repo, "chart", "tok"))
	cur, err := src.Current("Deployment", "api")
	if err != nil || dig(cur["api"], "requests", "cpu") != "250m" {
		t.Fatalf("link inside the repository: %v %v", cur, err)
	}
}

// The link out can sit behind a link that stays inside, or behind a file:// dependency.
func TestChartLinkOutBehindSomethingElse(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("123m"), 0o600)
	chart := map[string]string{
		"chart/Chart.yaml":            "apiVersion: v2\nname: c\nversion: 0.1.0\n",
		"chart/values.yaml":           "{}\n",
		"chart/templates/deploy.yaml": strings.Replace(deployment, "CPU", `{{ .Files.Get "d/tok" }}`, 1),
		"inside/keep":                 "",
	}
	repo := t.TempDir()
	write(t, repo, chart)
	if os.Symlink(filepath.Join(repo, "inside"), filepath.Join(repo, "chart", "d")) != nil {
		t.Skip("cannot create symlinks here")
	}
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(repo, "inside", "tok"))
	if _, err := (Source{Root: repo, Path: "chart"}).Current("Deployment", "api"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("nested link: %v", err)
	}

	repo = t.TempDir()
	chart["chart/Chart.yaml"] += "dependencies:\n  - name: evil\n    version: 0.1.0\n    repository: file://" + outside + "\n"
	write(t, repo, chart)
	if _, err := (Source{Root: repo, Path: "chart"}).Current("Deployment", "api"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("file:// dependency outside the repository: %v", err)
	}
}

// Reading one file and editing another would propose a change to the wrong environment.
func TestManifestDefinedTwice(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, map[string]string{
		"a-dev.yaml":  strings.Replace(deployment, "CPU", "100m", 1),
		"b-prod.yaml": strings.Replace(deployment, "CPU", "1000m", 1),
	})
	src := Source{Root: repo}
	if _, err := src.Current("Deployment", "api"); !errors.Is(err, ErrKeyRequired) {
		t.Errorf("Current: %v", err)
	}
	if _, err := src.Apply(Container{"Deployment", "api", "api"}, Changes{"requests.cpu": "50m"}); !errors.Is(err, ErrKeyRequired) {
		t.Errorf("Apply: %v", err)
	}
}

// Init containers and CronJobs are not proposed for, but an edit that moves them must be seen.
func TestVerifySeesEveryPodSpec(t *testing.T) {
	const doc = `apiVersion: batch/v1
kind: CronJob
metadata:
  name: report
spec:
  jobTemplate:
    spec:
      template:
        spec:
          initContainers:
            - name: fetch
              resources: {requests: {cpu: 100m}}
          containers:
            - name: report
              resources: {requests: {cpu: 100m}}
`
	before, err := ManifestResources([]byte(doc))
	if err != nil || len(before) != 2 || before[Container{"CronJob", "report", InitPrefix + "fetch"}] == nil {
		t.Fatalf("collected %v %v", before, err)
	}
	target := Container{"Deployment", "api", "api"}
	before[target] = map[string]any{"requests": map[string]any{"cpu": "500m"}}
	after, _ := ManifestResources([]byte(strings.Replace(doc, "fetch\n              resources: {requests: {cpu: 100m}}", "fetch\n              resources: {requests: {cpu: 250m}}", 1)))
	after[target] = map[string]any{"requests": map[string]any{"cpu": "250m"}}
	if err := verify(before, after, target, Changes{"requests.cpu": "250m"}); err == nil || !strings.Contains(err.Error(), "init:fetch") {
		t.Errorf("an init container moved with the edit: %v", err)
	}
}

func TestCheckResultOtherResources(t *testing.T) {
	ct := Container{"Deployment", "api", "api"}
	before := map[string]any{"requests": map[string]any{"cpu": "500m"}, "limits": map[string]any{"nvidia.com/gpu": 1, "ephemeral-storage": "1Gi"}}
	after := map[string]any{"requests": map[string]any{"cpu": "250m"}}
	if err := checkResult(ct, before, after, Changes{"requests.cpu": "250m"}); err == nil || !strings.Contains(err.Error(), "limits.") {
		t.Errorf("limits that are not cpu or memory were dropped: %v", err)
	}
	after["limits"] = before["limits"]
	if err := checkResult(ct, before, after, Changes{"requests.cpu": "250m"}); err != nil {
		t.Errorf("nothing else changed: %v", err)
	}
}

// A container with only a limit runs with request == limit, so the decrease cap applies to it.
func TestDecideLimitOnly(t *testing.T) {
	cur := map[string]any{"limits": map[string]any{"cpu": "2", "memory": "1Gi"}}
	rec := map[string]resource.Quantity{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("100Mi")}
	got := Decide(cur, rec, nil, Params{MinChange: 15, MaxDecrease: 50, MaxMemoryDecrease: 25})
	// The limit stays: it was written on purpose, and lowering it to a recommendation risks an OOM kill.
	if len(got) != 2 || got["requests.cpu"] != "1000m" || got["requests.memory"] != "768Mi" {
		t.Errorf("got %v", got)
	}
}

// Helm reads values as YAML 1.1. Reading them otherwise renders workloads Helm would not.
func TestReadValuesLikeHelm(t *testing.T) {
	v, err := ReadValues([]byte("enabled: no\n"))
	if err != nil || v["enabled"] != false {
		t.Errorf("got %#v %v", v, err)
	}
	if v, err := ReadValues(nil); err != nil || v == nil {
		t.Errorf("empty file: %#v %v", v, err)
	}
}

func TestSetKeepsCRLF(t *testing.T) {
	out, err := Set([]byte("api:\r\n  resources: {}\r\nother: 1\r\n"), []string{"api", "resources", "requests", "cpu"}, "100m")
	if err != nil || strings.Contains(strings.ReplaceAll(string(out), "\r\n", ""), "\n") {
		t.Errorf("mixed line endings: %q %v", out, err)
	}
}

// One values key sizes a container and an init container of the same workload. The edit is
// accepted, and the init container moves by the same fields. An init container of another
// workload moving is still refused.
func TestInitContainerSharingTheKey(t *testing.T) {
	const tmpl = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      initContainers:
        - name: setup
          resources: {{ toYaml .Values.resources | nindent 12 }}
      containers:
        - name: api
          resources: {{ toYaml .Values.resources | nindent 12 }}
`
	repo := t.TempDir()
	write(t, repo, map[string]string{
		"chart/Chart.yaml":            "apiVersion: v2\nname: c\nversion: 0.1.0\n",
		"chart/values.yaml":           "resources:\n  requests:\n    cpu: 500m\n",
		"chart/templates/deploy.yaml": tmpl,
	})
	src := Source{Root: repo, Path: "chart", Release: Release{Name: "r"}}
	target := Container{"Deployment", "api", "api"}
	found, err := Detect(filepath.Join(repo, "chart"), map[string]any{}, Release{Name: "r"})
	if f := found[target]; err != nil || !f.OK() || len(f.Init) != 1 {
		t.Fatalf("detect: %+v %v", f, err)
	}
	if _, err := src.Apply(target, Changes{"requests.cpu": "250m"}); err != nil {
		t.Fatal(err)
	}
	cur, _ := src.Current("Deployment", "api")
	if dig(cur["api"], "requests", "cpu") != "250m" || dig(cur[InitPrefix+"setup"], "requests", "cpu") != "250m" {
		t.Errorf("after the edit: %v", cur)
	}

	res := func(cpu string) map[string]any { return map[string]any{"requests": map[string]any{"cpu": cpu}} }
	other := Container{"Deployment", "worker", InitPrefix + "setup"}
	before := map[Container]map[string]any{target: res("500m"), other: res("500m")}
	after := map[Container]map[string]any{target: res("250m"), other: res("250m")}
	if err := verify(before, after, target, Changes{"requests.cpu": "250m"}); err == nil {
		t.Error("an init container of another workload moved and it passed")
	}
}
