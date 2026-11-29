package core

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
)

// Finding is the result of key detection for one container.
type Finding struct {
	Key    []string    // values key that sets this container's resources; nil if none was found
	Shared []Container // other containers the same key sets
	Init   []Container // init containers of the same workload the key also sets; they move with it
}

// OK means editing the key changes the target container and, at most, init containers of
// its own workload.
func (f Finding) OK() bool { return f.Key != nil && len(f.Shared) == 0 }

// Detect puts a marker value into every candidate resources key found in the values and the
// templates, renders, and sees which container receives which marker. It never guesses.
func Detect(chartPath string, vals map[string]any, rel Release) (map[Container]Finding, error) {
	base, err := Render(chartPath, vals, rel)
	if err != nil {
		return nil, err
	}
	c, err := loadChart(chartPath, copyMap(vals))
	if err != nil {
		return nil, err
	}
	merged, err := chartutil.CoalesceValues(c, copyMap(vals))
	if err != nil {
		return nil, err
	}
	cands := candidates(merged, nil, false)
	// Keys that exist only as comments in the default values (harbor does this) are found through
	// .Values references in the templates. Paths that overlap an existing candidate are dropped:
	// set together, the markers would overwrite each other.
refs:
	for _, p := range templateRefs(c, nil) {
		key := strings.Join(p, ".") + "."
		for _, q := range cands {
			other := strings.Join(q, ".") + "."
			if strings.HasPrefix(other, key) || strings.HasPrefix(key, other) {
				continue refs
			}
		}
		cands = append(cands, p)
	}

	probe := func(idx []int) (map[Container]int, error) {
		v := copyMap(vals)
		for _, i := range idx {
			setPath(v, cands[i], map[string]any{"requests": map[string]any{"cpu": sentinel(i)}})
		}
		got, err := Render(chartPath, v, rel)
		if err != nil {
			return nil, err
		}
		hit := map[Container]int{}
		for ct, res := range got {
			cpu := fmt.Sprint(dig(res, "requests", "cpu"))
			for _, i := range idx {
				if cpu == sentinel(i) {
					hit[ct] = i
				}
			}
		}
		return hit, nil
	}

	all := make([]int, len(cands))
	for i := range all {
		all[i] = i
	}
	hit, err := probe(all)
	if err != nil {
		// A key that is named resources but means something else broke the render: probe one
		// candidate at a time and drop the ones that break.
		hit = map[Container]int{}
		for _, i := range all {
			one, err := probe([]int{i})
			if err != nil {
				continue
			}
			for ct, i := range one {
				hit[ct] = i
			}
		}
	}

	out := map[Container]Finding{}
	for ct := range base {
		i, ok := hit[ct]
		if !ok {
			out[ct] = Finding{}
			continue
		}
		f := Finding{Key: cands[i]}
		for other, j := range hit {
			switch {
			case j != i || other == ct:
			case companion(ct, other):
				f.Init = append(f.Init, other)
			default:
				f.Shared = append(f.Shared, other)
			}
		}
		sort.Slice(f.Shared, func(a, b int) bool { return f.Shared[a].String() < f.Shared[b].String() })
		out[ct] = f
	}
	return out, nil
}

// companion reports whether other is an init container of target's workload. Charts often
// size a container and its init containers with one key. Such an edit is accepted, and the
// caller says so in the proposal.
func companion(target, other Container) bool {
	return other.Kind == target.Kind && other.Name == target.Name &&
		strings.HasPrefix(other.Container, InitPrefix) && !strings.HasPrefix(target.Container, InitPrefix)
}

func sentinel(i int) string { return fmt.Sprintf("%dm", 70001+i) }

// candidates collects the paths of everything shaped like resources: maps with requests or limits,
// and empty values that are named resources or sit under such a key (keda uses resources.operator).
// shortcut: keys inside lists (extraContainers[0].resources) are not considered; put indexes in the path when needed
func candidates(v map[string]any, prefix []string, underResources bool) [][]string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out [][]string
	for _, k := range keys {
		p := append(prefix[:len(prefix):len(prefix)], k)
		child, isMap := v[k].(map[string]any)
		_, hasReq := child["requests"]
		_, hasLim := child["limits"]
		named := k == "resources" || underResources
		switch {
		case hasReq || hasLim, named && (v[k] == nil || isMap && len(child) == 0):
			out = append(out, p)
		case isMap:
			out = append(out, candidates(child, p, named)...)
		}
	}
	return out
}

var valuesRef = regexp.MustCompile(`\.Values\.((?:[A-Za-z0-9_]+\.)*resources)\b`)

// templateRefs collects `.Values.<path>.resources` references from template text, prefixed with the
// subchart name where needed. Wrong candidates are harmless: the marker render filters them out.
func templateRefs(c *chart.Chart, prefix []string) [][]string {
	var out [][]string
	for _, t := range c.Templates {
		for _, m := range valuesRef.FindAllSubmatch(t.Data, -1) {
			out = append(out, append(prefix[:len(prefix):len(prefix)], strings.Split(string(m[1]), ".")...))
		}
	}
	for _, d := range c.Dependencies() {
		out = append(out, templateRefs(d, append(prefix[:len(prefix):len(prefix)], d.Name()))...)
	}
	return out
}
