package core

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Changes maps a field such as "requests.cpu" or "limits.memory" to its new value.
type Changes map[string]string

func (c Changes) sorted() []string {
	fields := make([]string, 0, len(c))
	for f := range c {
		fields = append(fields, f)
	}
	sort.Strings(fields) // same input, same diff
	return fields
}

func (c Changes) validate() error {
	for f, v := range c {
		switch f {
		case "requests.cpu", "requests.memory", "limits.cpu", "limits.memory":
		default:
			return fmt.Errorf("unsupported field %q", f)
		}
		if _, err := resource.ParseQuantity(v); err != nil {
			return fmt.Errorf("%s=%q: %w", f, v, err)
		}
	}
	return nil
}

// Apply returns the Helm values text src with the target container's resources changed.
// base is the merge of the values files with lower precedence than src. A nil key means detect it.
// It returns nothing unless the key is certain and re-rendering confirms the edit.
func Apply(chartPath string, base map[string]any, src []byte, rel Release, target Container, key []string, changes Changes) ([]byte, error) {
	if err := changes.validate(); err != nil {
		return nil, err
	}
	var fileVals map[string]any
	if err := yaml.Unmarshal(src, &fileVals); err != nil {
		return nil, err
	}
	vals := mergeMaps(base, fileVals)
	if key == nil {
		found, err := Detect(chartPath, vals, rel)
		if err != nil {
			return nil, err
		}
		f, ok := found[target]
		switch {
		case !ok:
			return nil, fmt.Errorf("%s is not in the rendered chart", target)
		case f.Key == nil:
			return nil, fmt.Errorf("%w: %s", ErrKeyRequired, target)
		case !f.OK():
			return nil, fmt.Errorf("%w: key %s of %s also sets %v", ErrKeyRequired, strings.Join(f.Key, "."), target, f.Shared)
		}
		key = f.Key
	}

	out := src
	for _, field := range changes.sorted() {
		var err error
		path := append(key[:len(key):len(key)], strings.Split(field, ".")...)
		if out, err = Set(out, path, changes[field]); err != nil {
			return nil, err
		}
	}

	// Verify by rendering: the target has the wanted values and no other container's resources moved.
	// shortcut: only container resources are compared (charts that generate random values or
	// certificates never render twice the same); compare whole manifests minus those fields if more is needed
	var newFileVals map[string]any
	if err := yaml.Unmarshal(out, &newFileVals); err != nil {
		return nil, err
	}
	before, err := Render(chartPath, vals, rel)
	if err != nil {
		return nil, err
	}
	after, err := Render(chartPath, mergeMaps(base, newFileVals), rel)
	if err != nil {
		return nil, fmt.Errorf("render after the edit failed: %w", err)
	}
	if len(before) != len(after) {
		return nil, fmt.Errorf("the edit changes which workloads are rendered")
	}
	if _, ok := after[target]; !ok {
		return nil, fmt.Errorf("%s is not in the rendered chart", target)
	}
	for ct, res := range after {
		if ct != target {
			if !reflect.DeepEqual(res, before[ct]) {
				return nil, fmt.Errorf("the edit also changes the resources of %s", ct)
			}
			continue
		}
		if err := checkResult(ct, before[ct], res, changes); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkResult checks that the final resources have the wanted values, that the container's
// other requests and limits are what they were, and that no request exceeds its limit.
func checkResult(ct Container, before, res map[string]any, changes Changes) error {
	for field, val := range changes {
		if got := fmt.Sprint(dig(res, strings.Split(field, ".")...)); got != val {
			return fmt.Errorf("%s ends up with %s=%s, want %s", ct, field, got, val)
		}
	}
	// Setting a values key can replace a chart default that also carried other fields
	// (a default of requests+limits loses its limits when only requests are written).
	for _, kind := range []string{"requests", "limits"} {
		for _, name := range []string{"cpu", "memory"} {
			if _, wanted := changes[kind+"."+name]; wanted {
				continue
			}
			if was, is := dig(before, kind, name), dig(res, kind, name); fmt.Sprint(was) != fmt.Sprint(is) {
				return fmt.Errorf("the edit would also change %s.%s of %s from %v to %v; write the container's full resources in the edited file first", kind, name, ct, was, is)
			}
		}
	}
	for _, name := range []string{"cpu", "memory"} {
		req, lim := dig(res, "requests", name), dig(res, "limits", name)
		if req == nil || lim == nil {
			continue
		}
		r, err1 := resource.ParseQuantity(fmt.Sprint(req))
		l, err2 := resource.ParseQuantity(fmt.Sprint(lim))
		if err1 == nil && err2 == nil && r.Cmp(l) > 0 {
			return fmt.Errorf("%s: %s request %v would exceed limit %v", ct, name, req, lim)
		}
	}
	return nil
}

// ApplyManifest changes the target container's resources in a plain manifest, which may hold several documents.
func ApplyManifest(src []byte, target Container, changes Changes) ([]byte, error) {
	if err := changes.validate(); err != nil {
		return nil, err
	}
	match := func(doc map[string]any) bool {
		return doc["kind"] == target.Kind && dig(doc, "metadata", "name") == target.Name
	}
	out := src
	for _, field := range changes.sorted() {
		var err error
		path := append([]string{"spec", "template", "spec", "containers", target.Container, "resources"}, strings.Split(field, ".")...)
		if out, err = setDoc(out, match, path, changes[field]); err != nil {
			return nil, err
		}
	}
	before, err := ManifestResources(src)
	if err != nil {
		return nil, err
	}
	res, err := ManifestResources(out)
	if err != nil {
		return nil, err
	}
	return out, checkResult(target, before[target], res[target], changes)
}

// ManifestResources reads each container's resources from manifest text.
func ManifestResources(src []byte) (map[Container]map[string]any, error) {
	_, docs, err := decodeAll(src)
	if err != nil {
		return nil, err
	}
	out := map[Container]map[string]any{}
	for _, doc := range docs {
		workloadContainers(doc, out)
	}
	return out, nil
}
