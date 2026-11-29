// Package controller turns recommendations into Git pull requests on each ResizePolicy's schedule.
package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/robfig/cron/v3"
	"github.com/spro1/resizeback/api/v1alpha1"
	"github.com/spro1/resizeback/core"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// GitCredentialsLabel marks Secrets in the operator namespace that hold repository credentials.
// Each has a `url` prefix and either a `token`, or GitHub App credentials
// (`githubAppID`, `githubAppInstallationID`, `githubAppPrivateKey`).
const GitCredentialsLabel = "resizeback.io/git-credentials"

type PolicyReconciler struct {
	client.Client
	Reader    client.Reader // uncached: never starts informers for CRDs that may be absent (VPA, Argo CD)
	Resolvers []SourceResolver
	Namespace string // operator namespace, where credential Secrets live
	// Goes into branch names. Branches are force-pushed, so two clusters proposing for the
	// same namespace name in one repository need different names here.
	ClusterName string
	GitHubAPI   string // empty derives it from the repository host
	Now         func() time.Time
	// For tests. When false only https repositories are accepted, which keeps out
	// transports like ext:: and paths on the operator's own filesystem.
	AllowAnyRepoURL bool
}

// +kubebuilder:rbac:groups=resizeback.io,resources=resizepolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=resizeback.io,resources=sourcebindings,verbs=get;list;create;update
// +kubebuilder:rbac:groups=resizeback.io,resources=resizeproposals,verbs=get;list;create;update;delete
// +kubebuilder:rbac:groups=resizeback.io,resources=resizepolicies/status;sourcebindings/status;resizeproposals/status,verbs=get;update
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list
// +kubebuilder:rbac:groups="",namespace=resizeback-system,resources=secrets,verbs=get;list
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=resizeback-system,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",namespace=resizeback-system,resources=events,verbs=create;patch

func (r *PolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ResizePolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

func (r *PolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pol v1alpha1.ResizePolicy
	if err := r.Get(ctx, req.NamespacedName, &pol); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	now := r.Now()
	sched, err := cron.ParseStandard(pol.Spec.Schedule)
	if err != nil {
		pol.Status.Message = "invalid schedule: " + err.Error()
		return ctrl.Result{}, r.Status().Update(ctx, &pol)
	}
	// Run once right after creation or a spec change, then follow the schedule.
	if last := pol.Status.LastRunTime; last != nil && pol.Status.ObservedGeneration == pol.Generation {
		if next := sched.Next(last.Time); now.Before(next) {
			return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
		}
	}
	msg, err := r.run(ctx, &pol, now)
	pol.Status.Message = msg
	if err != nil { // nothing was evaluated: say why and retry with backoff instead of waiting for the schedule
		pol.Status.Message = err.Error()
		if uerr := r.Status().Update(ctx, &pol); uerr != nil {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{}, err
	}
	pol.Status.LastRunTime = &metav1.Time{Time: now}
	pol.Status.ObservedGeneration = pol.Generation
	if err := r.Status().Update(ctx, &pol); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: sched.Next(now).Sub(now)}, nil
}

type workload struct {
	Kind string
	metav1.ObjectMeta
	Replicas int64 // pods the workload wants now; 0 when unknown
}

func (w workload) String() string { return w.Kind + "/" + w.Name }

// plan is one workload's proposal before it is published.
type plan struct {
	w       workload
	sb      *v1alpha1.SourceBinding
	prop    *v1alpha1.ResizeProposal // the existing proposal, if any
	repo    *repo
	gh      *github
	src     core.Source
	vpa     string
	changes []v1alpha1.ProposedChange
	per     map[string]core.Changes   // container → changes
	cur     map[string]map[string]any // container → resources in Git before the edit, init containers included
}

// unchanged reports whether an open pull request already proposes exactly this.
func (p *plan) unchanged() bool {
	return p.prop != nil && p.prop.Status.Phase == v1alpha1.PhasePROpen && reflect.DeepEqual(p.prop.Spec.Changes, p.changes)
}

// runState is what one policy run shares across workloads.
type runState struct {
	repos  map[string]*repo  // repoURL@revision → checkout
	tokens map[string]string // credential Secret → token
}

// Metrics, served on the manager's metrics endpoint.
var (
	runsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "resizeback_policy_runs_total", Help: "Policy runs that evaluated their workloads."})
	pullRequestsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "resizeback_pull_requests_total", Help: "Pull requests opened or updated. Dry runs are not counted."})
	failuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "resizeback_workload_failures_total", Help: "Workloads that could not be proposed for, by reason."}, []string{"reason"})
)

func init() {
	metrics.Registry.MustRegister(runsTotal, pullRequestsTotal, failuresTotal)
}

var vpaGVK = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscalerList"}

// run evaluates a policy once and returns a summary. One workload failing does not stop the rest.
// An error means the inputs could not be read and nothing was evaluated.
func (r *PolicyReconciler) run(ctx context.Context, pol *v1alpha1.ResizePolicy, now time.Time) (string, error) {
	logger := log.FromContext(ctx)
	sel, err := metav1.LabelSelectorAsSelector(&pol.Spec.Selector)
	if err != nil {
		return "invalid selector: " + err.Error(), nil
	}
	workloads, err := r.workloads(ctx, pol.Namespace, sel)
	if err != nil {
		return "", fmt.Errorf("cannot list workloads: %w", err)
	}
	vpas := &unstructured.UnstructuredList{}
	vpas.SetGroupVersionKind(vpaGVK)
	if err := r.Reader.List(ctx, vpas, client.InNamespace(pol.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return "the VerticalPodAutoscaler CRD is not installed; install the VPA recommender", nil
		}
		return "", fmt.Errorf("cannot list VerticalPodAutoscalers: %w", err)
	}
	var hpas autoscalingv2.HorizontalPodAutoscalerList
	if err := r.Reader.List(ctx, &hpas, client.InNamespace(pol.Namespace)); err != nil {
		return "", fmt.Errorf("cannot list HorizontalPodAutoscalers: %w", err)
	}
	var bindings v1alpha1.SourceBindingList
	if err := r.Reader.List(ctx, &bindings, client.InNamespace(pol.Namespace)); err != nil {
		return "", fmt.Errorf("cannot list SourceBindings: %w", err)
	}

	// shortcut: one deadline for all Git and GitHub work of the run, so a stalled host cannot
	// block the only worker forever; make it a flag if a namespace legitimately needs longer.
	// Status writes use the caller's context, so the outcome is still recorded after it.
	status := ctx
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	st := &runState{repos: map[string]*repo{}, tokens: map[string]string{}}
	defer func() {
		for _, rp := range st.repos {
			os.RemoveAll(rp.dir)
		}
	}()
	minAge := time.Duration(or(pol.Spec.Thresholds.MinObservationDays, 7)) * 24 * time.Hour
	var failed int
	results := map[*v1alpha1.SourceBinding]error{} // nil error = fine
	groups := map[string][]*plan{}                 // branch on a repository → members
	for _, w := range workloads {
		rec, vpaName, since := recommendation(vpas.Items, w)
		if rec == nil || now.Sub(since) < minAge {
			continue
		}
		sb, err := r.binding(ctx, bindings.Items, w)
		if err != nil {
			if sb != nil {
				results[sb] = err // reported on the binding below
			} else if !errors.Is(err, ErrNotManaged) {
				failed++
				failuresTotal.WithLabelValues(failureReason(err)).Inc()
				logger.Info("cannot locate the source", "workload", w.String(), "reason", err.Error())
			}
			continue
		}
		if sb == nil { // no CD tool manages it and nobody wrote a SourceBinding
			continue
		}
		p, err := r.plan(ctx, pol, sb, w, rec, vpaName, hpaSkips(hpas.Items, w), st, now)
		results[sb] = err
		if p != nil {
			key := sb.Spec.Git.RepoURL + "@" + sb.Spec.Git.Revision + " " + branch(r.ClusterName, pol, sb)
			groups[key] = append(groups[key], p)
		}
	}

	var published int
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		plans := groups[key]
		ok, errs := r.publish(ctx, pol, branch(r.ClusterName, pol, plans[0].sb), plans)
		if ok {
			published++
		}
		for p, err := range errs {
			results[p.sb] = err
		}
	}

	for sb, err := range results {
		cond := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Resolved"}
		if errors.Is(err, ErrNotManaged) { // not a failure: there is nothing to propose for
			cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, "NotManaged", "no CD application manages this workload any more; delete this binding or write one by hand"
		} else if err != nil {
			failed++
			logger.Info("cannot propose", "sourceBinding", sb.Name, "reason", err.Error())
			cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, failureReason(err), err.Error()
			failuresTotal.WithLabelValues(cond.Reason).Inc()
		}
		if meta.SetStatusCondition(&sb.Status.Conditions, cond) {
			if err := r.Status().Update(status, sb); err != nil {
				logger.Error(err, "cannot update SourceBinding status", "name", sb.Name)
			}
		}
	}
	runsTotal.Inc()
	verb := "opened or updated"
	if pol.Spec.PullRequest.DryRun {
		verb = "would be opened or updated (dry run)"
	} else {
		pullRequestsTotal.Add(float64(published))
	}
	return fmt.Sprintf("%d workloads checked, %d pull requests %s, %d failed", len(workloads), published, verb, failed), nil
}

// failureReason is the condition reason, and the metric label, for an error.
func failureReason(err error) string {
	switch {
	case errors.Is(err, core.ErrKeyRequired):
		return "KeyRequired"
	case errors.Is(err, core.ErrUnsupported):
		return "Unsupported"
	}
	return "Error"
}

// branch names the pull request a SourceBinding's workload goes into. Branches are
// force-pushed, so everything that makes two groups different has to be in the name:
// cluster, namespace, policy, the group itself and the base revision.
func branch(cluster string, pol *v1alpha1.ResizePolicy, sb *v1alpha1.SourceBinding) string {
	name := "resizeback/"
	if cluster != "" {
		name += cluster + "/"
	}
	name += sb.Namespace + "/" + pol.Name + "/"
	switch app := sb.Labels[v1alpha1.ApplicationLabel]; {
	case pol.Spec.PullRequest.GroupBy == "namespace":
		name += "_all"
	case pol.Spec.PullRequest.GroupBy != "workload" && app != "":
		name += "app-" + app
	default:
		name += sb.Name
	}
	if rev := sb.Spec.Git.Revision; rev != "" && rev != "HEAD" {
		name += "@" + rev
	}
	// Labels and revisions can hold what a ref name cannot ("..", "@{", a ".lock" ending).
	name = refUnsafe.ReplaceAllString(name, "-")
	return strings.TrimRight(name, "./")
}

var refUnsafe = regexp.MustCompile(`[^A-Za-z0-9._/@-]|\.\.+|@\{|\.lock(/|$)|/\.|//+`)

func (r *PolicyReconciler) workloads(ctx context.Context, ns string, sel labels.Selector) ([]workload, error) {
	opts := []client.ListOption{client.InNamespace(ns), client.MatchingLabelsSelector{Selector: sel}}
	var out []workload
	var deploys appsv1.DeploymentList
	if err := r.Reader.List(ctx, &deploys, opts...); err != nil {
		return nil, err
	}
	for _, o := range deploys.Items {
		out = append(out, workload{"Deployment", o.ObjectMeta, int64(ptr.Deref(o.Spec.Replicas, 1))})
	}
	var stss appsv1.StatefulSetList
	if err := r.Reader.List(ctx, &stss, opts...); err != nil {
		return nil, err
	}
	for _, o := range stss.Items {
		out = append(out, workload{"StatefulSet", o.ObjectMeta, int64(ptr.Deref(o.Spec.Replicas, 1))})
	}
	var dss appsv1.DaemonSetList
	if err := r.Reader.List(ctx, &dss, opts...); err != nil {
		return nil, err
	}
	for _, o := range dss.Items {
		out = append(out, workload{"DaemonSet", o.ObjectMeta, int64(o.Status.DesiredNumberScheduled)})
	}
	return out, nil
}

// recommendation returns the per-container targets of the VPA that points at the workload.
func recommendation(vpas []unstructured.Unstructured, w workload) (map[string]map[string]resource.Quantity, string, time.Time) {
	for _, vpa := range vpas {
		kind, _, _ := unstructured.NestedString(vpa.Object, "spec", "targetRef", "kind")
		name, _, _ := unstructured.NestedString(vpa.Object, "spec", "targetRef", "name")
		if kind != w.Kind || name != w.Name {
			continue
		}
		recs, _, _ := unstructured.NestedSlice(vpa.Object, "status", "recommendation", "containerRecommendations")
		out := map[string]map[string]resource.Quantity{}
		for _, raw := range recs {
			rec, _ := raw.(map[string]any)
			container, _ := rec["containerName"].(string)
			target, _ := rec["target"].(map[string]any)
			for res, v := range target {
				if q, err := resource.ParseQuantity(fmt.Sprint(v)); err == nil && (res == "cpu" || res == "memory") {
					if out[container] == nil {
						out[container] = map[string]resource.Quantity{}
					}
					out[container][res] = q
				}
			}
		}
		if len(out) > 0 {
			return out, vpa.GetName(), vpa.GetCreationTimestamp().Time
		}
	}
	return nil, "", time.Time{}
}

// hpaSkips names the resources an HPA scales the workload on by utilization.
// Changing their request would shift the scaling threshold.
func hpaSkips(hpas []autoscalingv2.HorizontalPodAutoscaler, w workload) map[string]bool {
	skip := map[string]bool{}
	for _, h := range hpas {
		if h.Spec.ScaleTargetRef.Kind != w.Kind || h.Spec.ScaleTargetRef.Name != w.Name {
			continue
		}
		for _, m := range h.Spec.Metrics {
			if m.Resource != nil && m.Resource.Target.Type == autoscalingv2.UtilizationMetricType {
				skip[string(m.Resource.Name)] = true
			}
			if m.ContainerResource != nil && m.ContainerResource.Target.Type == autoscalingv2.UtilizationMetricType {
				skip[string(m.ContainerResource.Name)] = true
			}
		}
	}
	return skip
}

// binding finds the workload's SourceBinding or creates one through a resolver.
// Bindings written by hand are never touched.
func (r *PolicyReconciler) binding(ctx context.Context, existing []v1alpha1.SourceBinding, w workload) (*v1alpha1.SourceBinding, error) {
	var sb *v1alpha1.SourceBinding
	for i := range existing {
		if ref := existing[i].Spec.TargetRef; ref.Kind == w.Kind && ref.Name == w.Name {
			sb = &existing[i]
			// One written by hand wins over a discovered one for the same workload.
			if by := sb.Labels[v1alpha1.DiscoveredByLabel]; by == "" || by == "manual" {
				return sb, nil
			}
		}
	}
	for _, res := range r.Resolvers {
		loc, err := res.Resolve(ctx, w.ObjectMeta)
		if errors.Is(err, ErrNotManaged) {
			continue
		}
		if err != nil {
			return sb, err // with the binding, if there is one, so the reason can be shown on it
		}
		spec := v1alpha1.SourceBindingSpec{
			TargetRef: v1alpha1.TargetRef{Kind: w.Kind, Name: w.Name},
			Git:       loc.Git, Path: loc.Path, Helm: loc.Helm,
		}
		lbls := map[string]string{v1alpha1.DiscoveredByLabel: res.Name()}
		if loc.Application != "" {
			lbls[v1alpha1.ApplicationLabel] = loc.Application
		}
		if sb == nil {
			sb = &v1alpha1.SourceBinding{
				ObjectMeta: metav1.ObjectMeta{Namespace: w.Namespace, Name: strings.ToLower(w.Kind) + "-" + w.Name, Labels: lbls},
				Spec:       spec,
			}
			return sb, r.Create(ctx, sb)
		}
		spec.Containers = sb.Spec.Containers                                          // keep keys the user added
		if !reflect.DeepEqual(sb.Spec, spec) || !reflect.DeepEqual(sb.Labels, lbls) { // the CD side changed
			sb.Spec, sb.Labels = spec, lbls
			return sb, r.Update(ctx, sb)
		}
		return sb, nil
	}
	if sb != nil { // a binding a resolver left behind: nothing manages the workload any more
		return sb, ErrNotManaged
	}
	return nil, nil
}

// plan works out what to propose for one workload. It returns nil when there is nothing to do.
func (r *PolicyReconciler) plan(ctx context.Context, pol *v1alpha1.ResizePolicy, sb *v1alpha1.SourceBinding, w workload,
	rec map[string]map[string]resource.Quantity, vpaName string, skip map[string]bool, st *runState, now time.Time) (*plan, error) {
	git := sb.Spec.Git
	if !r.AllowAnyRepoURL && !strings.HasPrefix(git.RepoURL, "https://") {
		return nil, fmt.Errorf("%w: only https repositories are supported (%s)", core.ErrUnsupported, git.RepoURL)
	}
	api, err := githubAPI(r.GitHubAPI, git.RepoURL)
	if err != nil {
		return nil, err
	}
	token, err := r.token(ctx, git.RepoURL, api, st, now)
	if err != nil {
		return nil, err
	}
	gh, err := newGitHub(api, git.RepoURL, token)
	if err != nil {
		return nil, err
	}
	p := &plan{w: w, sb: sb, gh: gh, vpa: vpaName, per: map[string]core.Changes{}}

	var prop v1alpha1.ResizeProposal
	switch err := r.Reader.Get(ctx, client.ObjectKey{Namespace: sb.Namespace, Name: sb.Name}, &prop); {
	case err == nil:
		p.prop = &prop
	case !apierrors.IsNotFound(err):
		return nil, err
	}
	if p.prop != nil && prop.Status.Phase == v1alpha1.PhasePROpen {
		pr, err := gh.state(ctx, prop.Status.PullRequestURL)
		if err != nil {
			return nil, err
		}
		if pr.State == "closed" {
			prop.Status.Phase = v1alpha1.PhaseClosed
			if pr.Merged {
				prop.Status.Phase = v1alpha1.PhaseMerged
			}
			if pr.ClosedAt != nil {
				prop.Status.ClosedTime = &metav1.Time{Time: *pr.ClosedAt}
			}
			if err := r.Status().Update(ctx, &prop); err != nil {
				return nil, err
			}
		}
	}
	// A person closing the pull request is a rejection: stay quiet for a while.
	if p.prop != nil && prop.Status.Phase == v1alpha1.PhaseClosed && prop.Status.ClosedTime != nil {
		snooze := time.Duration(or(pol.Spec.PullRequest.SnoozeOnCloseDays, 30)) * 24 * time.Hour
		if now.Sub(prop.Status.ClosedTime.Time) < snooze {
			return nil, nil
		}
	}

	key := git.RepoURL + "@" + git.Revision
	if p.repo = st.repos[key]; p.repo == nil {
		if p.repo, err = clone(ctx, git.RepoURL, git.Revision, token); err != nil {
			return nil, err
		}
		st.repos[key] = p.repo
	}
	p.src = core.Source{Root: p.repo.dir, Path: sb.Spec.Path, Release: core.Release{Namespace: sb.Namespace}, Keys: map[string][]string{}}
	if sb.Spec.Helm != nil {
		p.src.Release.Name, p.src.ValueFiles = sb.Spec.Helm.ReleaseName, sb.Spec.Helm.ValueFiles
	}
	for _, c := range sb.Spec.Containers {
		p.src.Keys[c.Name] = strings.Split(c.ResourcesPath, ".")
	}
	// Current values come from Git, not from the cluster: Git is the source of truth.
	cur, err := p.src.Current(w.Kind, w.Name)
	if err != nil {
		return nil, err
	}
	p.cur = cur
	maxDecrease := or(pol.Spec.Thresholds.MaxDecreasePercent, 50)
	params := core.Params{
		MinChange:         float64(or(pol.Spec.Thresholds.MinChangePercent, 15)),
		MaxDecrease:       float64(maxDecrease),
		MaxMemoryDecrease: float64(or(pol.Spec.Thresholds.MaxMemoryDecreasePercent, min(maxDecrease, 25))),
		Min:               map[string]*resource.Quantity{"cpu": pol.Spec.Bounds.CPU.Min, "memory": pol.Spec.Bounds.Memory.Min},
		KeepRatio:         pol.Spec.Limits.Strategy == "keepRatio",
	}
	containers := make([]string, 0, len(cur))
	for c := range cur {
		containers = append(containers, c)
	}
	sort.Strings(containers)
	for _, c := range containers {
		ch := core.Decide(cur[c], rec[c], skip, params)
		if len(ch) == 0 {
			continue
		}
		p.per[c] = ch
		for _, field := range []string{"requests.cpu", "requests.memory", "limits.cpu", "limits.memory"} {
			if to, ok := ch[field]; ok {
				kind, res, _ := strings.Cut(field, ".")
				from := ""
				if m, _ := cur[c][kind].(map[string]any); m[res] != nil {
					from = fmt.Sprint(m[res])
				}
				p.changes = append(p.changes, v1alpha1.ProposedChange{Container: c, Field: field, From: from, To: to})
			}
		}
	}
	if len(p.changes) == 0 {
		// Nothing to propose any more. What an earlier run recorded is out of date.
		switch {
		case p.prop == nil:
		case p.prop.Status.Phase == v1alpha1.PhaseDryRun:
			return nil, client.IgnoreNotFound(r.Delete(context.WithoutCancel(ctx), p.prop))
		case p.prop.Status.Phase == v1alpha1.PhasePROpen:
			return p, nil // joins its group with no changes, so the pull request is rebuilt without it
		}
		return nil, nil
	}
	return p, nil
}

// initChanges lists what an edit did to the workload's init containers. A values key can
// size a container and its init containers together; the proposal has to say so.
func initChanges(before, after map[string]map[string]any) []v1alpha1.ProposedChange {
	var out []v1alpha1.ProposedChange
	names := make([]string, 0, len(after))
	for c := range after {
		if strings.HasPrefix(c, core.InitPrefix) {
			names = append(names, c)
		}
	}
	sort.Strings(names)
	for _, c := range names {
		for _, field := range []string{"requests.cpu", "requests.memory", "limits.cpu", "limits.memory"} {
			kind, res, _ := strings.Cut(field, ".")
			val := func(m map[string]any) string {
				if rm, _ := m[kind].(map[string]any); rm[res] != nil {
					return fmt.Sprint(rm[res])
				}
				return ""
			}
			if from, to := val(before[c]), val(after[c]); from != to {
				out = append(out, v1alpha1.ProposedChange{Container: c, Field: field, From: from, To: to})
			}
		}
	}
	return out
}

// publish puts a group of plans on one branch, one commit per workload, and opens or
// updates the pull request. It reports whether anything was pushed, and each plan's error.
func (r *PolicyReconciler) publish(ctx context.Context, pol *v1alpha1.ResizePolicy, branch string, plans []*plan) (bool, map[*plan]error) {
	errs := map[*plan]error{}
	failAll := func(ps []*plan, err error) (bool, map[*plan]error) {
		for _, p := range ps {
			errs[p] = err
		}
		return false, errs
	}
	rp, gh := plans[0].repo, plans[0].gh
	if err := rp.startBranch(ctx, branch); err != nil {
		return failAll(plans, err)
	}
	var done, dropped []*plan
	for _, p := range plans {
		if len(p.per) == 0 { // was in the pull request, needs no change now
			dropped = append(dropped, p)
			continue
		}
		var files []string
		var err error
		for _, c := range sortedContainers(p.per) {
			var file string
			if file, err = p.src.Apply(core.Container{Kind: p.w.Kind, Name: p.w.Name, Container: c}, p.per[c]); err != nil {
				break
			}
			files = append(files, file)
		}
		if err == nil {
			var after map[string]map[string]any
			if after, err = p.src.Current(p.w.Kind, p.w.Name); err == nil {
				p.changes = append(p.changes, initChanges(p.cur, after)...)
			}
		}
		if err == nil {
			err = rp.commit(ctx, files, fmt.Sprintf("Right-size %s in %s", p.w, p.w.Namespace))
		}
		if err != nil {
			rp.reset(ctx)
			errs[p] = err
			continue
		}
		done = append(done, p)
	}
	// Pushing the same content again only notifies reviewers.
	same := len(dropped) == 0
	for _, p := range done {
		same = same && p.unchanged()
	}
	if same {
		return false, errs
	}
	if len(done) == 0 { // every member dropped out (failures aside): nothing is left to propose
		if pol.Spec.PullRequest.DryRun || len(dropped) == 0 {
			return false, errs
		}
		// Close first, then clear the records: left as they are, the next run would read our
		// own closing as a person's rejection and snooze the workloads.
		url := dropped[0].prop.Status.PullRequestURL
		if err := gh.close(ctx, url); err != nil {
			return failAll(dropped, err)
		}
		r.clearProposals(ctx, pol.Namespace, url, nil)
		return false, errs
	}
	if pol.Spec.PullRequest.DryRun {
		for _, p := range done {
			// An open pull request stays on record: overwriting it would lose its URL.
			if p.prop != nil && p.prop.Status.Phase == v1alpha1.PhasePROpen {
				continue
			}
			if err := r.record(ctx, p, ""); err != nil {
				errs[p] = err
			}
		}
		return true, errs
	}
	if err := rp.push(ctx, branch); err != nil {
		return failAll(done, err)
	}
	title := fmt.Sprintf("Right-size %s in %s", done[0].w, done[0].w.Namespace)
	if len(done) > 1 {
		title = fmt.Sprintf("Right-size %d workloads in %s", len(done), done[0].w.Namespace)
	}
	pr, err := gh.ensurePR(ctx, branch, rp.base, title, prBody(done))
	if err != nil {
		return failAll(done, err)
	}
	if labels := pol.Spec.PullRequest.Labels; len(labels) > 0 {
		if err := gh.addLabels(ctx, pr.Number, labels); err != nil { // the pull request is open; a missing label is not worth failing for
			log.FromContext(ctx).Info("cannot label the pull request", "url", pr.HTMLURL, "reason", err.Error())
		}
	}
	in := map[string]bool{}
	for _, p := range done {
		in[p.sb.Name] = true
		if err := r.record(ctx, p, pr.HTMLURL); err != nil {
			errs[p] = err
		}
	}
	// The branch was rebuilt from these members only. A workload that was in the pull request
	// before and is not now (it failed this time, or needs no change any more) must not go on
	// saying it is open there.
	r.clearProposals(ctx, pol.Namespace, pr.HTMLURL, in)
	return true, errs
}

// clearProposals empties the status of the namespace's proposals that say they are open in
// the pull request at url, except the ones named in keep.
func (r *PolicyReconciler) clearProposals(ctx context.Context, namespace, url string, keep map[string]bool) {
	ctx = context.WithoutCancel(ctx)
	var props v1alpha1.ResizeProposalList
	if err := r.Reader.List(ctx, &props, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "cannot list ResizeProposals")
	}
	for i := range props.Items {
		if prop := &props.Items[i]; !keep[prop.Name] && prop.Status.Phase == v1alpha1.PhasePROpen && prop.Status.PullRequestURL == url {
			prop.Status = v1alpha1.ResizeProposalStatus{}
			if err := r.Status().Update(ctx, prop); err != nil {
				log.FromContext(ctx).Error(err, "cannot clear a stale ResizeProposal", "name", prop.Name)
			}
		}
	}
}

// record stores the plan as the workload's ResizeProposal. No url means a dry run.
func (r *PolicyReconciler) record(ctx context.Context, p *plan, url string) error {
	ctx = context.WithoutCancel(ctx) // what was pushed must be recorded even when the run's deadline has passed
	prop := p.prop
	if prop == nil {
		prop = &v1alpha1.ResizeProposal{ObjectMeta: metav1.ObjectMeta{Namespace: p.sb.Namespace, Name: p.sb.Name}}
	}
	prop.Spec = v1alpha1.ResizeProposalSpec{SourceBindingRef: p.sb.Name, Changes: p.changes}
	if err := controllerutil.SetOwnerReference(p.sb, prop, r.Scheme()); err != nil {
		return err
	}
	var err error
	if p.prop == nil {
		err = r.Create(ctx, prop)
	} else {
		err = r.Update(ctx, prop)
	}
	if err != nil {
		return err
	}
	prop.Status = v1alpha1.ResizeProposalStatus{Phase: v1alpha1.PhasePROpen, PullRequestURL: url}
	if url == "" {
		prop.Status.Phase = v1alpha1.PhaseDryRun
	}
	return r.Status().Update(ctx, prop)
}

func sortedContainers(m map[string]core.Changes) []string {
	out := make([]string, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// requestDelta sums what a plan changes in requests per pod: millicores and bytes.
// Init containers are left out; they do not add to what a running pod requests.
func requestDelta(p *plan) (cpu, memory int64) {
	for _, c := range p.changes {
		if strings.HasPrefix(c.Container, core.InitPrefix) || c.From == "" {
			continue
		}
		from, err1 := resource.ParseQuantity(c.From)
		to, err2 := resource.ParseQuantity(c.To)
		if err1 != nil || err2 != nil {
			continue
		}
		switch c.Field {
		case "requests.cpu":
			cpu += to.MilliValue() - from.MilliValue()
		case "requests.memory":
			memory += to.Value() - from.Value()
		}
	}
	return cpu, memory
}

// deltaText words a change in requests: "CPU -500m, memory -256Mi". Empty when nothing moved.
func deltaText(cpu, memory int64) string {
	var parts []string
	if cpu != 0 {
		parts = append(parts, fmt.Sprintf("CPU %+dm", cpu))
	}
	if mib := memory / (1 << 20); mib != 0 {
		parts = append(parts, fmt.Sprintf("memory %+dMi", mib))
	}
	return strings.Join(parts, ", ")
}

func prBody(plans []*plan) string {
	var b strings.Builder
	b.WriteString("Proposed resource changes, based on VerticalPodAutoscaler target recommendations.\n")
	var totalCPU, totalMemory int64
	for _, p := range plans {
		cpu, memory := requestDelta(p)
		totalCPU, totalMemory = totalCPU+cpu*p.w.Replicas, totalMemory+memory*p.w.Replicas
	}
	if total := deltaText(totalCPU, totalMemory); total != "" && len(plans) > 1 {
		fmt.Fprintf(&b, "\nRequests in total, at the current replica counts: %s.\n", total)
	}
	for _, p := range plans {
		fmt.Fprintf(&b, "\n### `%s` in `%s`\n\nSource of the recommendation: VerticalPodAutoscaler `%s`.\n\n", p.w, p.w.Namespace, p.vpa)
		b.WriteString("| Container | Field | Current | Proposed |\n| --- | --- | --- | --- |\n")
		init := false
		for _, c := range p.changes {
			from := c.From
			if from == "" {
				from = "(unset)"
			}
			init = init || strings.HasPrefix(c.Container, core.InitPrefix)
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.Container, c.Field, from, c.To)
		}
		if cpu, memory := requestDelta(p); p.w.Replicas > 0 && deltaText(cpu, memory) != "" {
			pods := "1 pod"
			if p.w.Replicas != 1 {
				pods = fmt.Sprintf("%d pods", p.w.Replicas)
			}
			fmt.Fprintf(&b, "\nRequests across %s: %s.\n", pods, deltaText(cpu*p.w.Replicas, memory*p.w.Replicas))
		}
		if init {
			b.WriteString("\nContainers marked `init:` are init containers that the same setting sizes. No recommendation covers them; they change because the setting is shared. Check that they still have enough.\n")
		}
	}
	b.WriteString("\nNothing changes in the cluster until this is merged and your CD tool syncs it. Close this pull request to reject the proposal; it will not be proposed again during the snooze period.\n")
	return b.String()
}

// token picks the credential Secret whose url is the longest prefix of the repository URL
// and returns its token, minting a GitHub App installation token when that is what it holds.
func (r *PolicyReconciler) token(ctx context.Context, repoURL, api string, st *runState, now time.Time) (string, error) {
	var secrets corev1.SecretList
	if err := r.Reader.List(ctx, &secrets, client.InNamespace(r.Namespace), client.MatchingLabels{GitCredentialsLabel: "true"}); err != nil {
		return "", err
	}
	var best *corev1.Secret
	bestLen := -1
	for i, s := range secrets.Items {
		prefix := strings.TrimSuffix(string(s.Data["url"]), "/")
		// Match on a path boundary only: https://git.corp must not match https://git.corp.evil.com.
		if prefix != "" && (repoURL == prefix || strings.HasPrefix(repoURL, prefix+"/")) && len(prefix) > bestLen {
			best, bestLen = &secrets.Items[i], len(prefix)
		}
	}
	if best == nil {
		return "", nil
	}
	if token := strings.TrimSpace(string(best.Data["token"])); token != "" {
		return token, nil
	}
	if len(best.Data["githubAppPrivateKey"]) == 0 {
		return "", fmt.Errorf("credential Secret %s has neither token nor githubAppPrivateKey", best.Name)
	}
	if token, ok := st.tokens[best.Name]; ok {
		return token, nil
	}
	token, err := appToken(ctx, api, strings.TrimSpace(string(best.Data["githubAppID"])),
		strings.TrimSpace(string(best.Data["githubAppInstallationID"])), best.Data["githubAppPrivateKey"], now)
	if err != nil {
		return "", err
	}
	st.tokens[best.Name] = token
	return token, nil
}

func or(v *int32, def int32) int32 {
	if v == nil {
		return def
	}
	return *v
}
