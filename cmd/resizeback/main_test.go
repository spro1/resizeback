package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shape `krr simple -f json` produces, cut down to what is read.
const krrJSON = `{"scans": [
  {"object": {"kind": "Deployment", "name": "api", "namespace": "shop", "container": "api"},
   "recommended": {"requests": {"cpu": {"value": 0.1, "severity": "WARNING"}, "memory": {"value": 943718400, "severity": "OK"}},
                   "limits": {"cpu": {"value": null}, "memory": {"value": 943718400}}}},
  {"object": {"kind": "Deployment", "name": "api", "namespace": "shop", "container": "sidecar"},
   "recommended": {"requests": {"cpu": {"value": "?"}, "memory": {"value": null}}}},
  {"object": {"kind": "Deployment", "name": "api", "namespace": "other", "container": "api"},
   "recommended": {"requests": {"cpu": {"value": 4}}}},
  {"object": {"kind": "Deployment", "name": "elsewhere", "namespace": "shop", "container": "x"},
   "recommended": {"requests": {"cpu": {"value": 1}}}}
]}`

func TestKRR(t *testing.T) {
	repo := t.TempDir()
	if err := os.CopyFS(filepath.Join(repo, "chart"), os.DirFS("../../core/testdata/chart")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "krr.json"), []byte(krrJSON), 0o644)
	var out bytes.Buffer
	err := run("krr", []string{"-f", filepath.Join(repo, "krr.json"), "-repo", repo, "-path", "chart", "-namespace", "shop"}, &out)
	if err != nil {
		t.Fatal(err, out.String())
	}
	// cpu 500m → 100m is capped at -50%; memory 1Gi → 900Mi is under the 15% threshold.
	// No data ("?", null), another namespace, and a workload from another source are skipped.
	if got := out.String(); got != "SET   Deployment/api api requests.cpu=250m (chart/values.yaml)\n" {
		t.Errorf("output:\n%s", got)
	}
	if values, _ := os.ReadFile(filepath.Join(repo, "chart/values.yaml")); !strings.Contains(string(values), "cpu: 250m\n      memory: 1Gi") {
		t.Errorf("values.yaml:\n%s", values)
	}
}
