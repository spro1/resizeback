package core

import (
	"fmt"
	"math"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Params are the thresholds that turn a recommendation into a proposal.
type Params struct {
	MinChange         float64 // percent; smaller changes are ignored
	MaxDecrease       float64 // percent; cap on a single CPU decrease
	MaxMemoryDecrease float64 // percent; cap on a single memory decrease
	Min               map[string]*resource.Quantity
	KeepRatio         bool // always scale limits with requests
}

const mi = 1 << 20

// Internal units: millicores for cpu, bytes for memory.
func val(name string, q resource.Quantity) float64 {
	if name == "cpu" {
		return float64(q.MilliValue())
	}
	return float64(q.Value())
}

func round(name string, v float64) float64 {
	if name == "cpu" {
		return math.Ceil(v)
	}
	return math.Ceil(v/mi) * mi
}

// format writes a quantity the way people do: whole cores as 1 and 2, whole gibibytes as 1Gi.
func format(name string, v float64) string {
	if name == "cpu" {
		if m := int64(v); m > 0 && m%1000 == 0 {
			return fmt.Sprint(m / 1000)
		}
		return fmt.Sprintf("%dm", int64(v))
	}
	if n := int64(v / mi); n > 0 && n%1024 == 0 {
		return fmt.Sprintf("%dGi", n/1024)
	}
	return fmt.Sprintf("%dMi", int64(v/mi))
}

func quantityAt(res map[string]any, kind, name string) (float64, bool) {
	m, _ := res[kind].(map[string]any)
	if m[name] == nil {
		return 0, false
	}
	q, err := resource.ParseQuantity(fmt.Sprint(m[name]))
	return val(name, q), err == nil
}

// Decide returns the fields to change for one container.
// cur is the container's resources in Git, rec the recommended requests, and
// skip names resources that must not be touched (for example, ones an HPA scales on).
func Decide(cur map[string]any, rec map[string]resource.Quantity, skip map[string]bool, p Params) Changes {
	changes := Changes{}
	for _, name := range []string{"cpu", "memory"} {
		target, ok := rec[name]
		if !ok || skip[name] {
			continue
		}
		want := val(name, target)
		if min := p.Min[name]; min != nil {
			want = math.Max(want, val(name, *min))
		}
		maxDecrease := p.MaxDecrease
		if name == "memory" { // too little memory kills the pod; too little CPU only slows it
			maxDecrease = p.MaxMemoryDecrease
		}
		req, hasReq := quantityAt(cur, "requests", name)
		lim, hasLim := quantityAt(cur, "limits", name)
		implicit := !hasReq && hasLim // Kubernetes defaults the request to the limit
		if implicit {
			req, hasReq = lim, true
		}
		if hasReq {
			want = math.Max(want, req*(1-maxDecrease/100))
		}
		want = round(name, want)
		if hasReq && (want == req || req > 0 && math.Abs(want-req)/req*100 < p.MinChange) {
			continue
		}
		changes["requests."+name] = format(name, want)

		if !hasLim {
			continue
		}
		newLim := lim
		switch {
		case implicit: // only the request was missing: write it and leave the limit where it is
		case hasReq && lim == req: // request == limit moves together
			newLim = want
		case hasReq && req > 0 && (p.KeepRatio || want > lim):
			newLim = round(name, lim*want/req)
		case want > lim:
			newLim = want
		}
		if newLim != lim {
			changes["limits."+name] = format(name, newLim)
		}
	}
	return changes
}
