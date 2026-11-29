// Package core is the logic the operator and the CLI share: rendering charts, finding the
// values key behind a container's resources, and editing source files in place.
package core

import (
	"io"
	"strings"

	"gopkg.in/yaml.v3"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

// Container identifies one container of a rendered workload.
type Container struct{ Kind, Name, Container string }

func (c Container) String() string { return c.Kind + "/" + c.Name + " " + c.Container }

// The chart is loaded again for every render: ProcessDependencies modifies it.
func loadChart(chartPath string, vals map[string]any) (*chart.Chart, error) {
	c, err := loader.Load(chartPath)
	if err != nil {
		return nil, err
	}
	return c, chartutil.ProcessDependencies(c, vals)
}

// Release is the release name and namespace to render with. Workload names depend on it.
type Release struct{ Name, Namespace string }

// Render renders a chart without a cluster and returns each container's resources.
func Render(chartPath string, vals map[string]any, rel Release) (map[Container]map[string]any, error) {
	if rel.Name == "" {
		rel.Name = "release"
	}
	if rel.Namespace == "" {
		rel.Namespace = "default"
	}
	vals = copyMap(vals)
	c, err := loadChart(chartPath, vals)
	if err != nil {
		return nil, err
	}
	caps := chartutil.DefaultCapabilities.Copy()
	// The default (1.20) trips the kubeVersion checks of current charts.
	caps.KubeVersion = chartutil.KubeVersion{Version: "v1.31.0", Major: "1", Minor: "31"}
	rv, err := chartutil.ToRenderValues(c, vals, chartutil.ReleaseOptions{Name: rel.Name, Namespace: rel.Namespace, IsInstall: true}, caps)
	if err != nil {
		return nil, err
	}
	files, err := engine.Render(c, rv)
	if err != nil {
		return nil, err
	}
	out := map[Container]map[string]any{}
	for name, content := range files {
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		dec := yaml.NewDecoder(strings.NewReader(content))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				if err != io.EOF {
					// Not YAML: skip the file. If the target was in it, that shows up as a missing container.
				}
				break
			}
			workloadContainers(doc, out)
		}
	}
	return out, nil
}

// workloadContainers collects the resources of each container in one manifest document.
func workloadContainers(doc map[string]any, out map[Container]map[string]any) {
	kind, _ := doc["kind"].(string)
	// shortcut: only the three kinds VPA usually targets; add the pod spec path of CronJob and others when needed
	if kind != "Deployment" && kind != "StatefulSet" && kind != "DaemonSet" {
		return
	}
	wname, _ := dig(doc, "metadata", "name").(string)
	cs, _ := dig(doc, "spec", "template", "spec", "containers").([]any)
	for _, raw := range cs {
		cm, _ := raw.(map[string]any)
		cname, _ := cm["name"].(string)
		res, _ := cm["resources"].(map[string]any)
		out[Container{kind, wname, cname}] = res
	}
}

// dig walks a path. In a list it picks the item whose name equals the path element.
func dig(v any, path ...string) any {
	for _, k := range path {
		switch t := v.(type) {
		case map[string]any:
			v = t[k]
		case []any:
			v = nil
			for _, item := range t {
				if m, _ := item.(map[string]any); m != nil && m["name"] == k {
					v = m
					break
				}
			}
		default:
			return nil
		}
	}
	return v
}

// setPath sets a value, creating maps on the way. It never creates list items.
func setPath(m map[string]any, path []string, val any) {
	for i := 0; i < len(path)-1; i++ {
		switch next := m[path[i]].(type) {
		case map[string]any:
			m = next
		case []any:
			i++
			item, _ := dig(next, path[i]).(map[string]any)
			if item == nil {
				return
			}
			m = item
		default:
			n := map[string]any{}
			m[path[i]] = n
			m = n
		}
	}
	m[path[len(path)-1]] = val
}

// mergeMaps returns base overlaid with over, like several -f flags to helm.
func mergeMaps(base, over map[string]any) map[string]any {
	out := copyMap(base)
	for k, v := range over {
		if om, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = mergeMaps(bm, om)
				continue
			}
			v = copyMap(om)
		}
		out[k] = v
	}
	return out
}

// Only maps are copied. Slices are never modified, so sharing them is fine.
func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if child, ok := v.(map[string]any); ok {
			v = copyMap(child)
		}
		out[k] = v
	}
	return out
}
