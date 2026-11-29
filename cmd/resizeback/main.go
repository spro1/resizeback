// resizeback runs the core library without a cluster.
//
//	resizeback detect -chart DIR|TGZ [-values FILE]
//	resizeback set    -chart DIR|TGZ -values FILE -workload Deployment/api -container api [-cpu 200m] [-memory 640Mi]
//	resizeback krr    -f krr.json -path charts/shop [-repo .] [-values values.yaml,values-prod.yaml] [-release shop]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/spro1/resizeback/core"
	"k8s.io/apimachinery/pkg/api/resource"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: resizeback detect|set|krr [flags]")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(cmd string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	switch cmd {
	case "detect":
		chart := fs.String("chart", "", "chart directory or .tgz")
		values := fs.String("values", "", "values file")
		release := fs.String("release", "", "Helm release name; workload names depend on it")
		fs.Parse(args)
		return detect(out, *chart, *values, *release)
	case "set":
		chart := fs.String("chart", "", "chart directory or .tgz")
		values := fs.String("values", "", "values file to edit")
		workload := fs.String("workload", "", "Kind/name")
		container := fs.String("container", "", "container name")
		cpu := fs.String("cpu", "", "new CPU request")
		memory := fs.String("memory", "", "new memory request")
		release := fs.String("release", "", "Helm release name; workload names depend on it")
		fs.Parse(args)
		return set(*chart, *values, *workload, *container, *cpu, *memory, *release)
	case "krr":
		file := fs.String("f", "", "KRR result, from `krr simple -f json`")
		repo := fs.String("repo", ".", "repository checkout")
		path := fs.String("path", "", "application directory in the repository (chart, kustomization or manifests)")
		values := fs.String("values", "", "Helm values files relative to -path, comma separated; the last one is edited")
		release := fs.String("release", "", "Helm release name")
		namespace := fs.String("namespace", "", "only apply scans from this namespace; also the Helm release namespace")
		p := core.Params{}
		fs.Float64Var(&p.MinChange, "min-change", 15, "ignore changes smaller than this percent")
		fs.Float64Var(&p.MaxDecrease, "max-decrease", 50, "cap on a single CPU decrease, percent")
		fs.Float64Var(&p.MaxMemoryDecrease, "max-memory-decrease", 25, "cap on a single memory decrease, percent")
		fs.Parse(args)
		src := core.Source{Root: *repo, Path: *path, Release: core.Release{Name: *release, Namespace: *namespace}}
		if *values != "" {
			src.ValueFiles = strings.Split(*values, ",")
		}
		return krr(out, *file, src, *namespace, p)
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func detect(out io.Writer, chart, values, release string) error {
	vals := map[string]any{}
	if values != "" {
		src, err := os.ReadFile(values)
		if err != nil {
			return err
		}
		if vals, err = core.ReadValues(src); err != nil {
			return err
		}
	}
	found, err := core.Detect(chart, vals, core.Release{Name: release})
	if err != nil {
		return err
	}
	cts := make([]core.Container, 0, len(found))
	for ct := range found {
		// Only what proposals are made for. Jobs, test Pods and init containers are rendered
		// too, but only so that a key they share with a target shows up as SHARED.
		switch ct.Kind {
		case "Deployment", "StatefulSet", "DaemonSet":
			if !strings.HasPrefix(ct.Container, core.InitPrefix) {
				cts = append(cts, ct)
			}
		}
	}
	sort.Slice(cts, func(a, b int) bool { return cts[a].String() < cts[b].String() })
	ok := 0
	for _, ct := range cts {
		f := found[ct]
		switch {
		case f.OK():
			ok++
			also := ""
			if len(f.Init) > 0 {
				also = fmt.Sprintf(" (also sets %v)", f.Init)
			}
			fmt.Fprintf(out, "OK      %s\t%s%s\n", ct, strings.Join(f.Key, "."), also)
		case f.Key != nil:
			fmt.Fprintf(out, "SHARED  %s\t%s (also sets %v)\n", ct, strings.Join(f.Key, "."), f.Shared)
		default:
			fmt.Fprintf(out, "NONE    %s\n", ct)
		}
	}
	fmt.Fprintf(out, "%d/%d\n", ok, len(cts))
	return nil
}

func set(chart, values, workload, container, cpu, memory, release string) error {
	kind, name, ok := strings.Cut(workload, "/")
	if !ok || values == "" || container == "" || cpu == "" && memory == "" {
		return fmt.Errorf("need -values, -workload Kind/name, -container, and -cpu or -memory")
	}
	src, err := os.ReadFile(values)
	if err != nil {
		return err
	}
	req := core.Changes{}
	if cpu != "" {
		req["requests.cpu"] = cpu
	}
	if memory != "" {
		req["requests.memory"] = memory
	}
	out, err := core.Apply(chart, nil, src, core.Release{Name: release}, core.Container{Kind: kind, Name: name, Container: container}, nil, req)
	if err != nil {
		return err
	}
	return os.WriteFile(values, out, 0o644)
}

type krrScan struct {
	core.Container
	Namespace string
	Requests  map[string]resource.Quantity
}

// krrScans reads the scans of a KRR JSON result. CPU is in cores and memory in bytes;
// a value can be missing, null or "?" when KRR has no data.
func krrScans(data []byte) ([]krrScan, error) {
	var result struct {
		Scans []struct {
			Object      struct{ Kind, Name, Namespace, Container string }
			Recommended struct{ Requests map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	var out []krrScan
	for _, s := range result.Scans {
		scan := krrScan{core.Container{Kind: s.Object.Kind, Name: s.Object.Name, Container: s.Object.Container}, s.Object.Namespace, map[string]resource.Quantity{}}
		for res, raw := range s.Recommended.Requests {
			var wrapped struct{ Value json.RawMessage }
			if json.Unmarshal(raw, &wrapped) == nil && wrapped.Value != nil {
				raw = wrapped.Value
			}
			var v float64
			if json.Unmarshal(raw, &v) != nil || v <= 0 {
				continue
			}
			switch res {
			case "cpu":
				scan.Requests[res] = *resource.NewMilliQuantity(int64(math.Ceil(v*1000)), resource.DecimalSI)
			case "memory":
				scan.Requests[res] = *resource.NewQuantity(int64(v), resource.BinarySI)
			}
		}
		out = append(out, scan)
	}
	return out, nil
}

// krr applies a KRR result to one source in a checkout and prints what it changed.
func krr(out io.Writer, file string, src core.Source, namespace string, p core.Params) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	scans, err := krrScans(data)
	if err != nil {
		return err
	}
	current := map[string]map[string]map[string]any{} // workload → container → resources
	var failed int
	from := map[core.Container]string{} // container → namespace of the scan applied to it
	for _, s := range scans {
		if namespace != "" && s.Namespace != namespace {
			continue
		}
		// A source describes one namespace. Two scans for the same container would be applied
		// on top of each other.
		if ns, seen := from[s.Container]; seen {
			return fmt.Errorf("%s is in the result for namespaces %s and %s; pass -namespace", s.Container, ns, s.Namespace)
		}
		from[s.Container] = s.Namespace
		key := s.Kind + "/" + s.Name
		if _, ok := current[key]; !ok {
			var err error
			if current[key], err = src.Current(s.Kind, s.Name); err != nil && !strings.Contains(err.Error(), "not found in") {
				return err // the source cannot be read at all, which is not the same as "not in this source"
			}
		}
		cur, ok := current[key][s.Container.Container]
		if !ok {
			continue
		}
		changes := core.Decide(cur, s.Requests, nil, p)
		if len(changes) == 0 {
			continue
		}
		edited, err := src.Apply(s.Container, changes)
		if err != nil {
			failed++
			fmt.Fprintf(out, "SKIP  %s: %v\n", s.Container, err)
			continue
		}
		fields := make([]string, 0, len(changes))
		for f := range changes {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			fmt.Fprintf(out, "SET   %s %s=%s (%s)\n", s.Container, f, changes[f], edited)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d containers could not be edited", failed)
	}
	return nil
}
