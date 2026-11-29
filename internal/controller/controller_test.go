package controller

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spro1/resizeback/api/v1alpha1"
	"github.com/spro1/resizeback/core"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const webManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: web
          image: web # main
          resources:
            requests:
              cpu: 500m
              memory: 1Gi
`

// fakeGitHub implements the pull request endpoints the operator uses.
type fakeGitHub struct {
	*httptest.Server
	prs                      map[int]*pullRequest
	heads                    map[int]string
	created, patched, labels int
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{prs: map[int]*pullRequest{}, heads: map[int]string{}}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t0ken" {
			t.Errorf("call without the token: %s %s", r.Method, r.URL)
		}
		var in struct{ Head, State string }
		json.NewDecoder(r.Body).Decode(&in)
		var n int
		var tail string
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/repos/acme/deploy/"), "issues/%d/%s", &n, &tail)
		if tail == "labels" && r.Method == "POST" {
			g.labels++
			w.Write([]byte("[]"))
			return
		}
		switch _, err := fmt.Sscanf(r.URL.Path, "/repos/acme/deploy/pulls/%d", &n); {
		case r.Method == "POST" && r.URL.Path == "/repos/acme/deploy/pulls":
			g.created++
			n = len(g.prs) + 1
			g.prs[n] = &pullRequest{Number: n, State: "open", HTMLURL: fmt.Sprintf("%s/acme/deploy/pull/%d", g.URL, n)}
			g.heads[n] = in.Head
			json.NewEncoder(w).Encode(g.prs[n])
		case r.Method == "GET" && r.URL.Path == "/repos/acme/deploy/pulls":
			open := []*pullRequest{}
			for n, pr := range g.prs {
				if pr.State == "open" && "acme:"+g.heads[n] == r.URL.Query().Get("head") {
					open = append(open, pr)
				}
			}
			json.NewEncoder(w).Encode(open)
		case err == nil && g.prs[n] != nil:
			if r.Method == "PATCH" {
				g.patched++
				if in.State != "" {
					g.prs[n].State = in.State
				}
			}
			json.NewEncoder(w).Encode(g.prs[n])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGitHub) openPR(head string) *pullRequest {
	for n, pr := range g.prs {
		if g.heads[n] == head && pr.State == "open" {
			return pr
		}
	}
	return nil
}

// Only the cluster and GitHub are fake. Cloning, editing, render verification and pushing are real.
func TestReconcile(t *testing.T) {
	ctx := context.Background()

	// The remote: one Helm chart and one plain manifest.
	remote := filepath.Join(t.TempDir(), "acme", "deploy.git")
	git(t, "", "init", "--bare", "-b", "main", remote)
	seed := t.TempDir()
	git(t, "", "clone", remote, seed)
	if err := os.CopyFS(filepath.Join(seed, "charts/shop"), os.DirFS("../../core/testdata/chart")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(seed, "charts/shop/values-prod.yaml"), []byte("# production\napi:\n  resources:\n    requests:\n      cpu: 500m # generous\n"), 0o644)
	os.MkdirAll(filepath.Join(seed, "plain"), 0o755)
	os.WriteFile(filepath.Join(seed, "plain/web.yaml"), []byte(webManifest), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "seed")
	git(t, seed, "push", "origin", "HEAD:main")

	gh := newFakeGitHub(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) // a Thursday
	old := metav1.NewTime(now.Add(-30 * 24 * time.Hour))
	vpa := func(kind, target, container, cpu, mem string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling.k8s.io/v1", "kind": "VerticalPodAutoscaler",
			"metadata": map[string]any{"name": target, "namespace": "shop", "creationTimestamp": old.Format(time.RFC3339)},
			"spec":     map[string]any{"targetRef": map[string]any{"kind": kind, "name": target}},
			"status": map[string]any{"recommendation": map[string]any{"containerRecommendations": []any{
				map[string]any{"containerName": container, "target": map[string]any{"cpu": cpu, "memory": mem}},
			}}},
		}}
	}
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "shop", "namespace": "argocd"},
		"spec": map[string]any{"source": map[string]any{
			"repoURL": remote, "targetRevision": "main", "path": "charts/shop",
			"helm": map[string]any{"valueFiles": []any{"values-prod.yaml"}},
		}},
	}}
	tracked := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "shop",
			Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Kind:shop/" + name}}
	}
	util := int32(70)
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	v1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ResizePolicy{}, &v1alpha1.SourceBinding{}, &v1alpha1.ResizeProposal{}).
		WithObjects(
			&v1alpha1.ResizePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "shop"}, Spec: v1alpha1.ResizePolicySpec{
				Schedule: "0 9 * * 1", PullRequest: v1alpha1.PullRequestSpec{Labels: []string{"right-sizing"}}}},
			// Three workloads of one Argo CD application, all from the same Helm chart.
			&appsv1.Deployment{ObjectMeta: tracked("api")}, vpa("Deployment", "api", "api", "100m", "300Mi"),
			&appsv1.DaemonSet{ObjectMeta: tracked("agent")}, vpa("DaemonSet", "agent", "agent", "100m", "100Mi"),
			// worker-a shares its values key with worker-b, so it must be refused without spoiling the others.
			&appsv1.StatefulSet{ObjectMeta: tracked("worker-a")}, vpa("StatefulSet", "worker-a", "worker", "100m", "100Mi"),
			app,
			// A plain manifest bound by hand. An HPA scales it on CPU.
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}},
			vpa("Deployment", "web", "web", "100m", "700Mi"),
			&v1alpha1.SourceBinding{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: v1alpha1.SourceBindingSpec{
				TargetRef: v1alpha1.TargetRef{Kind: "Deployment", Name: "web"}, Git: v1alpha1.GitSource{RepoURL: remote}, Path: "plain"}},
			&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "web"},
				Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
					Name: "cpu", Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &util}}}}}},
			// No VPA: skipped.
			&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop"}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "git", Namespace: "resizeback-system", Labels: map[string]string{GitCredentialsLabel: "true"}},
				Data: map[string][]byte{"url": []byte(filepath.Dir(remote)), "token": []byte("t0ken\n")}},
		).Build()
	r := &PolicyReconciler{Client: c, Reader: c, Namespace: "resizeback-system", GitHubAPI: gh.URL, AllowAnyRepoURL: true,
		Resolvers: []SourceResolver{ArgoCD{Reader: c, Namespace: "argocd"}}, Now: func() time.Time { return now }}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "shop", Name: "default"}}
	reconcile := func() string {
		t.Helper()
		res, err := r.Reconcile(ctx, req)
		if err != nil || res.RequeueAfter <= 0 {
			t.Fatalf("reconcile: %+v %v", res, err)
		}
		var pol v1alpha1.ResizePolicy
		if err := c.Get(ctx, req.NamespacedName, &pol); err != nil {
			t.Fatal(err)
		}
		return pol.Status.Message
	}
	proposal := func(name string) v1alpha1.ResizeProposal {
		var p v1alpha1.ResizeProposal
		c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: name}, &p)
		return p
	}

	// 0. Dry run: proposals are recorded, nothing is pushed and no pull request is opened.
	setDryRun := func(v bool) {
		t.Helper()
		var pol v1alpha1.ResizePolicy
		if err := c.Get(ctx, req.NamespacedName, &pol); err != nil {
			t.Fatal(err)
		}
		pol.Spec.PullRequest.DryRun = v
		pol.Generation++ // the fake client does not; a spec change must run without waiting for the schedule
		if err := c.Update(ctx, &pol); err != nil {
			t.Fatal(err)
		}
	}
	setDryRun(true)
	if msg := reconcile(); msg != "5 workloads checked, 2 pull requests would be opened or updated (dry run), 1 failed" {
		t.Fatalf("dry run message: %s", msg)
	}
	if p := proposal("deployment-api"); p.Status.Phase != v1alpha1.PhaseDryRun || p.Status.PullRequestURL != "" || len(p.Spec.Changes) != 2 {
		t.Errorf("dry run proposal: %+v", p)
	}
	if refs := git(t, remote, "for-each-ref", "refs/heads/resizeback"); refs != "" || gh.created != 0 {
		t.Errorf("dry run pushed or opened something: %q created=%d", refs, gh.created)
	}
	setDryRun(false)

	// 1. First run: one pull request for the application, one for the hand-bound workload.
	if msg := reconcile(); msg != "5 workloads checked, 2 pull requests opened or updated, 1 failed" {
		t.Fatalf("message: %s", msg)
	}
	// Helm: the comment survives; cpu is capped at -50%, memory (1Gi from the layer below) at -25%
	// and added as a new key; the agent's key, absent from every values file, is appended.
	want := "# production\napi:\n  resources:\n    requests:\n      cpu: 250m # generous\n      memory: 768Mi\nagent:\n  resources:\n    requests:\n      cpu: 100m\n      memory: 100Mi\n"
	if got := git(t, remote, "show", "resizeback/shop/default/app-shop@main:charts/shop/values-prod.yaml"); got+"\n" != want {
		t.Errorf("values-prod.yaml:\n%s", got)
	}
	if n := git(t, remote, "rev-list", "--count", "main..resizeback/shop/default/app-shop@main"); n != "2" {
		t.Errorf("want one commit per workload, got %s", n)
	}
	// Manifest: cpu is left alone because the HPA scales on it; only memory moves.
	if got := git(t, remote, "show", "resizeback/shop/default/web:plain/web.yaml"); got+"\n" != strings.Replace(webManifest, "memory: 1Gi", "memory: 768Mi", 1) {
		t.Errorf("web.yaml:\n%s", got)
	}
	if got := git(t, remote, "show", "main:plain/web.yaml"); got+"\n" != webManifest {
		t.Error("main was modified")
	}
	var sb v1alpha1.SourceBinding
	c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: "deployment-api"}, &sb)
	if sb.Labels[v1alpha1.DiscoveredByLabel] != "argocd" || sb.Labels[v1alpha1.ApplicationLabel] != "shop" ||
		sb.Spec.Helm.ReleaseName != "shop" || len(sb.Status.Conditions) != 1 || sb.Status.Conditions[0].Reason != "Resolved" {
		t.Errorf("SourceBinding: %+v", sb)
	}
	c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: "statefulset-worker-a"}, &sb)
	if len(sb.Status.Conditions) != 1 || sb.Status.Conditions[0].Reason != "KeyRequired" {
		t.Errorf("shared key: %+v", sb.Status.Conditions)
	}
	wantChanges := []v1alpha1.ProposedChange{
		{Container: "api", Field: "requests.cpu", From: "500m", To: "250m"},
		{Container: "api", Field: "requests.memory", From: "1Gi", To: "768Mi"},
	}
	api, agent := proposal("deployment-api"), proposal("daemonset-agent")
	if api.Status.Phase != v1alpha1.PhasePROpen || api.Status.PullRequestURL == "" || !reflect.DeepEqual(api.Spec.Changes, wantChanges) {
		t.Errorf("ResizeProposal: %+v", api)
	}
	if agent.Status.PullRequestURL != api.Status.PullRequestURL {
		t.Error("workloads of one application should share a pull request")
	}
	if gh.created != 2 || gh.labels != 2 {
		t.Errorf("created=%d labels=%d", gh.created, gh.labels)
	}

	if testutil.ToFloat64(runsTotal) < 2 || testutil.ToFloat64(pullRequestsTotal) != 2 || testutil.ToFloat64(failuresTotal.WithLabelValues("KeyRequired")) < 1 {
		t.Errorf("metrics: runs=%v pull requests=%v KeyRequired=%v", testutil.ToFloat64(runsTotal), testutil.ToFloat64(pullRequestsTotal), testutil.ToFloat64(failuresTotal.WithLabelValues("KeyRequired")))
	}

	// 2. Nothing runs before the schedule says so.
	reconcile()
	if gh.created != 2 {
		t.Errorf("ran before the schedule: %d", gh.created)
	}

	// 3. Next week: same proposal as the open pull request, so no push and no update,
	// even though one member of the group keeps failing.
	sha := git(t, remote, "rev-parse", "resizeback/shop/default/app-shop@main")
	now = now.Add(7 * 24 * time.Hour)
	if msg := reconcile(); msg != "5 workloads checked, 0 pull requests opened or updated, 1 failed" {
		t.Errorf("message: %s", msg)
	}
	if gh.created != 2 || gh.patched != 0 || git(t, remote, "rev-parse", "resizeback/shop/default/app-shop@main") != sha {
		t.Errorf("same proposal was pushed again: created=%d patched=%d", gh.created, gh.patched)
	}

	// 4. A person closes the application's pull request: its workloads are snoozed.
	closed := now
	pr := gh.openPR("resizeback/shop/default/app-shop@main")
	pr.State, pr.ClosedAt = "closed", &closed
	now = now.Add(7 * 24 * time.Hour)
	reconcile()
	if api, agent := proposal("deployment-api"), proposal("daemonset-agent"); api.Status.Phase != v1alpha1.PhaseClosed || agent.Status.Phase != v1alpha1.PhaseClosed || gh.created != 2 {
		t.Errorf("closed pull request: %s %s created=%d", api.Status.Phase, agent.Status.Phase, gh.created)
	}
	// 5. After the snooze it is proposed again.
	now = now.Add(31 * 24 * time.Hour)
	reconcile()
	if api := proposal("deployment-api"); api.Status.Phase != v1alpha1.PhasePROpen || gh.created != 3 {
		t.Errorf("after snooze: phase=%s created=%d", api.Status.Phase, gh.created)
	}

	// 6. The agent drops out of the group (no recommendation any more) while the api's
	// proposal changes. The branch is rebuilt without the agent, so its proposal must stop
	// saying it is in that pull request.
	if agent := proposal("daemonset-agent"); agent.Status.Phase != v1alpha1.PhasePROpen {
		t.Fatalf("agent before dropping out: %s", agent.Status.Phase)
	}
	if err := c.Delete(ctx, vpa("DaemonSet", "agent", "agent", "100m", "100Mi")); err != nil {
		t.Fatal(err)
	}
	apiVPA := vpa("Deployment", "api", "api", "400m", "300Mi")
	if err := c.Get(ctx, client.ObjectKeyFromObject(apiVPA), apiVPA); err != nil {
		t.Fatal(err)
	}
	unstructured.SetNestedSlice(apiVPA.Object, []any{map[string]any{"containerName": "api", "target": map[string]any{"cpu": "400m", "memory": "300Mi"}}}, "status", "recommendation", "containerRecommendations")
	if err := c.Update(ctx, apiVPA); err != nil {
		t.Fatal(err)
	}
	now = now.Add(7 * 24 * time.Hour)
	reconcile()
	if n := git(t, remote, "rev-list", "--count", "main..resizeback/shop/default/app-shop@main"); n != "1" {
		t.Errorf("branch should hold the api's commit only, got %s commits", n)
	}
	if api, agent := proposal("deployment-api"), proposal("daemonset-agent"); api.Status.Phase != v1alpha1.PhasePROpen || agent.Status.Phase != "" || agent.Status.PullRequestURL != "" {
		t.Errorf("after the agent dropped out: api=%s agent=%+v", api.Status.Phase, agent.Status)
	}

	// 7. The api's recommendation comes to match Git. Nothing is left to propose in its pull
	// request, so the operator closes it, and does not take its own closing for a rejection.
	recommend := func(cpu, mem string) {
		t.Helper()
		v := vpa("Deployment", "api", "api", cpu, mem)
		if err := c.Get(ctx, client.ObjectKeyFromObject(v), v); err != nil {
			t.Fatal(err)
		}
		unstructured.SetNestedSlice(v.Object, []any{map[string]any{"containerName": "api", "target": map[string]any{"cpu": cpu, "memory": mem}}}, "status", "recommendation", "containerRecommendations")
		if err := c.Update(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	open := gh.openPR("resizeback/shop/default/app-shop@main")
	recommend("500m", "1Gi")
	now = now.Add(7 * 24 * time.Hour)
	reconcile()
	if api := proposal("deployment-api"); open.State != "closed" || api.Status.Phase != "" {
		t.Errorf("nothing left to propose: pull request %s, proposal %+v", open.State, api.Status)
	}
	// A week later there is a difference again: proposed at once, no snooze.
	recommend("100m", "300Mi")
	now = now.Add(7 * 24 * time.Hour)
	created := gh.created
	reconcile()
	if api := proposal("deployment-api"); api.Status.Phase != v1alpha1.PhasePROpen || gh.created != created+1 {
		t.Errorf("proposed again: %+v created=%d", api.Status, gh.created-created)
	}

	// 8. A dry-run preview that no longer holds is removed.
	gh.openPR("resizeback/shop/default/app-shop@main").State = "closed" // merged or closed by a person; either way not open
	var prop v1alpha1.ResizeProposal
	c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: "deployment-api"}, &prop)
	prop.Status = v1alpha1.ResizeProposalStatus{Phase: v1alpha1.PhaseDryRun}
	if err := c.Status().Update(ctx, &prop); err != nil {
		t.Fatal(err)
	}
	recommend("500m", "1Gi")
	setDryRun(true)
	reconcile()
	if err := c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: "deployment-api"}, &prop); !apierrors.IsNotFound(err) {
		t.Errorf("stale dry-run proposal is still there: %v %+v", err, prop.Status)
	}
}

func TestCloneRevision(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "r.git")
	git(t, "", "init", "--bare", "-b", "main", remote)
	seed := t.TempDir()
	git(t, "", "clone", remote, seed)
	os.WriteFile(filepath.Join(seed, "f"), nil, 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "seed")
	git(t, seed, "tag", "v1")
	git(t, seed, "push", "origin", "HEAD:main", "v1")
	sha := git(t, seed, "rev-parse", "HEAD")
	for rev, wantBase := range map[string]string{"main": "main", "": "main", "HEAD": "main", "v1": "", sha: "", "nosuchbranch": ""} {
		r, err := clone(context.Background(), remote, rev, "")
		switch {
		case wantBase != "":
			if err != nil || r.base != wantBase {
				t.Errorf("%q: base %v, %v", rev, r, err)
			}
		case rev == "nosuchbranch":
			if err == nil || errors.Is(err, core.ErrUnsupported) {
				t.Errorf("%q: %v", rev, err)
			}
		case !errors.Is(err, core.ErrUnsupported):
			t.Errorf("%q should be reported as unsupported: %v", rev, err)
		}
		if r != nil {
			os.RemoveAll(r.dir)
		}
	}
}

func TestInitChanges(t *testing.T) {
	res := func(cpu string) map[string]any { return map[string]any{"requests": map[string]any{"cpu": cpu}} }
	before := map[string]map[string]any{"app": res("500m"), "init:setup": res("500m"), "init:other": res("100m")}
	after := map[string]map[string]any{"app": res("250m"), "init:setup": res("250m"), "init:other": res("100m")}
	want := []v1alpha1.ProposedChange{{Container: "init:setup", Field: "requests.cpu", From: "500m", To: "250m"}}
	if got := initChanges(before, after); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestBranch(t *testing.T) {
	sb := func(name, app string) *v1alpha1.SourceBinding {
		s := &v1alpha1.SourceBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
		if app != "" {
			s.Labels = map[string]string{v1alpha1.ApplicationLabel: app}
		}
		return s
	}
	pol := func(groupBy string) *v1alpha1.ResizePolicy {
		return &v1alpha1.ResizePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: v1alpha1.ResizePolicySpec{PullRequest: v1alpha1.PullRequestSpec{GroupBy: groupBy}}}
	}
	for _, tc := range []struct{ cluster, groupBy, name, app, rev, want string }{
		{"", "", "deployment-api", "shop", "", "resizeback/shop/default/app-shop"},
		{"", "", "web", "", "", "resizeback/shop/default/web"}, // no application: falls back to the workload
		{"", "workload", "deployment-api", "shop", "", "resizeback/shop/default/deployment-api"},
		{"", "namespace", "deployment-api", "shop", "", "resizeback/shop/default/_all"},
		{"prod-kr", "", "deployment-api", "shop", "", "resizeback/prod-kr/shop/default/app-shop"},
		// Two base branches in one group would otherwise force-push over each other.
		{"", "namespace", "deployment-api", "shop", "staging", "resizeback/shop/default/_all@staging"},
	} {
		b := sb(tc.name, tc.app)
		b.Spec.Git.Revision = tc.rev
		if got := branch(tc.cluster, pol(tc.groupBy), b); got != tc.want {
			t.Errorf("%+v: got %s", tc, got)
		}
	}
}

func TestArgoCDUnsupported(t *testing.T) {
	for name, source := range map[string]map[string]any{
		"multiple sources": {"sources": []any{map[string]any{"repoURL": "https://x"}}},
		"helm repository":  {"source": map[string]any{"repoURL": "https://charts.example.com", "chart": "shop"}},
		"inline values":    {"source": map[string]any{"repoURL": "https://x", "path": ".", "helm": map[string]any{"valuesObject": map[string]any{"a": int64(1)}}}},
	} {
		app := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": "shop", "namespace": "argocd"}, "spec": source,
		}}
		c := fake.NewClientBuilder().WithObjects(app).Build()
		_, err := ArgoCD{Reader: c, Namespace: "argocd"}.Resolve(context.Background(), metav1.ObjectMeta{Name: "api", Namespace: "shop", Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:shop/api"}})
		if err == nil || !strings.Contains(err.Error(), core.ErrUnsupported.Error()) {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := fake.NewClientBuilder().Build()
	if _, err := (ArgoCD{Reader: c, Namespace: "argocd"}).Resolve(context.Background(), metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/instance": "helm-only"}}); err != ErrNotManaged {
		t.Errorf("no such application should be ErrNotManaged: %v", err)
	}
}

func TestToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	minted := 0
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// GitHub accepts the request only if the JWT is signed by the App's key.
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if r.URL.Path != "/app/installations/42/access_tokens" || len(parts) != 3 {
			t.Errorf("unexpected call: %s %s", r.Method, r.URL)
			return
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			t.Errorf("bad JWT signature: %v", err)
		}
		claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if !strings.Contains(string(claims), `"iss":"7"`) {
			t.Errorf("claims: %s", claims)
		}
		minted++
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"installation-token"}`))
	}))
	defer gh.Close()

	secret := func(name, url string, data map[string][]byte) *corev1.Secret {
		data["url"] = []byte(url)
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ops", Labels: map[string]string{GitCredentialsLabel: "true"}}, Data: data}
	}
	c := fake.NewClientBuilder().WithObjects(
		secret("pat", "https://git.corp/acme", map[string][]byte{"token": []byte("secret")}),
		secret("app", "https://git.corp/apps", map[string][]byte{"githubAppID": []byte("7"), "githubAppInstallationID": []byte("42"), "githubAppPrivateKey": keyPEM}),
	).Build()
	r := &PolicyReconciler{Reader: c, Namespace: "ops"}
	st := &runState{tokens: map[string]string{}}
	for url, want := range map[string]string{
		"https://git.corp/acme/deploy":   "secret",
		"https://git.corp/acme-evil/x":   "", // the prefix must end on a path boundary
		"https://git.corp.evil.com/acme": "",
		"https://git.corp/apps/one":      "installation-token",
		"https://git.corp/apps/two":      "installation-token",
	} {
		if got, err := r.token(context.Background(), url, gh.URL, st, time.Now()); got != want || err != nil {
			t.Errorf("%s: got %q %v", url, got, err)
		}
	}
	if minted != 1 {
		t.Errorf("installation token should be minted once per run, got %d", minted)
	}
}

// Helm puts app.kubernetes.io/instance on its releases too, so the label alone must not
// bind a workload to an Application of the same name.
func TestArgoCDInstanceLabel(t *testing.T) {
	app := func(resources []any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": "shop", "namespace": "argocd"},
			"spec":     map[string]any{"source": map[string]any{"repoURL": "https://github.com/acme/deploy", "path": "charts/shop"}},
			"status":   map[string]any{"resources": resources},
		}}
	}
	w := metav1.ObjectMeta{Name: "api", Namespace: "shop", Labels: map[string]string{"app.kubernetes.io/instance": "shop"}}
	c := fake.NewClientBuilder().WithObjects(app(nil)).Build()
	if _, err := (ArgoCD{Reader: c, Namespace: "argocd"}).Resolve(context.Background(), w); !errors.Is(err, ErrNotManaged) {
		t.Errorf("not among the Application's resources: %v", err)
	}
	c = fake.NewClientBuilder().WithObjects(app([]any{map[string]any{"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "api"}})).Build()
	if loc, err := (ArgoCD{Reader: c, Namespace: "argocd"}).Resolve(context.Background(), w); err != nil || loc.Application != "shop" {
		t.Errorf("listed by the Application: %v %v", loc, err)
	}
}

// The tracking annotation can be copied onto any object. It counts only when it names the workload.
func TestArgoCDTrackingIDOfAnotherWorkload(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "shop", "namespace": "argocd"},
		"spec":     map[string]any{"source": map[string]any{"repoURL": "https://github.com/acme/deploy", "path": "charts/shop"}},
	}}
	c := fake.NewClientBuilder().WithObjects(app).Build()
	w := metav1.ObjectMeta{Name: "unrelated", Namespace: "other", Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:shop/api"}}
	if _, err := (ArgoCD{Reader: c, Namespace: "argocd"}).Resolve(context.Background(), w); !errors.Is(err, ErrNotManaged) {
		t.Errorf("got %v", err)
	}
}

// A binding written by hand wins, whatever order the two are listed in.
func TestManualBindingWins(t *testing.T) {
	target := v1alpha1.TargetRef{Kind: "Deployment", Name: "api"}
	manual := v1alpha1.SourceBinding{ObjectMeta: metav1.ObjectMeta{Name: "api"}, Spec: v1alpha1.SourceBindingSpec{TargetRef: target}}
	found := v1alpha1.SourceBinding{ObjectMeta: metav1.ObjectMeta{Name: "deployment-api", Labels: map[string]string{v1alpha1.DiscoveredByLabel: "argocd"}}, Spec: v1alpha1.SourceBindingSpec{TargetRef: target}}
	w := workload{Kind: "Deployment", ObjectMeta: metav1.ObjectMeta{Name: "api"}}
	for _, list := range [][]v1alpha1.SourceBinding{{manual, found}, {found, manual}} {
		if sb, err := (&PolicyReconciler{}).binding(context.Background(), list, w); err != nil || sb.Name != "api" {
			t.Errorf("got %v %v", sb, err)
		}
	}
}

func TestBranchIsAValidRef(t *testing.T) {
	pol := &v1alpha1.ResizePolicy{ObjectMeta: metav1.ObjectMeta{Name: "nightly.lock"}}
	sb := &v1alpha1.SourceBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "api", Labels: map[string]string{v1alpha1.ApplicationLabel: "a..b"}}}
	sb.Spec.Git.Revision = "{x}~1"
	name := branch("", pol, sb)
	if out, err := exec.Command("git", "check-ref-format", "refs/heads/"+name).CombinedOutput(); err != nil {
		t.Errorf("%s: %v %s", name, err, out)
	}
}

func TestPRBodyTotals(t *testing.T) {
	plans := []*plan{
		{w: workload{Kind: "Deployment", ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "shop"}, Replicas: 2}, changes: []v1alpha1.ProposedChange{
			{Container: "api", Field: "requests.cpu", From: "500m", To: "250m"},
			{Container: "api", Field: "requests.memory", From: "512Mi", To: "384Mi"},
			{Container: "init:setup", Field: "requests.cpu", From: "500m", To: "250m"}, // not part of a running pod's requests
		}},
		{w: workload{Kind: "Deployment", ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "shop"}, Replicas: 1}, changes: []v1alpha1.ProposedChange{
			{Container: "worker", Field: "requests.cpu", From: "50m", To: "224m"},
			{Container: "worker", Field: "limits.cpu", From: "", To: "1"}, // no previous value, no delta
		}},
	}
	body := prBody(plans)
	for _, want := range []string{
		"Requests in total, at the current replica counts: CPU -326m, memory -256Mi.",
		"Requests across 2 pods: CPU -500m, memory -256Mi.",
		"Requests across 1 pod: CPU +174m.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}
