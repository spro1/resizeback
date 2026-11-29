// operator runs the controller that writes recommendations back to Git as pull requests.
package main

import (
	"flag"
	"os"
	"strings"
	"time"

	"github.com/spro1/resizeback/api/v1alpha1"
	"github.com/spro1/resizeback/internal/controller"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func main() {
	namespace := flag.String("namespace", envOr("POD_NAMESPACE", "resizeback-system"), "operator namespace; repository credential Secrets are read from here")
	resolvers := flag.String("resolvers", "argocd", "source resolvers to enable, comma separated")
	argoNS := flag.String("argocd-namespace", "argocd", "namespace of Argo CD Applications")
	githubAPI := flag.String("github-api-url", "", "GitHub API URL; empty derives it from the repository host")
	clusterName := flag.String("cluster-name", "", "put into pull request branch names; set it when several clusters propose to the same repository")
	leaderElect := flag.Bool("leader-elect", false, "enable leader election; required when running more than one replica")
	flag.Parse()
	ctrl.SetLogger(zap.New())
	log := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme, HealthProbeBindAddress: ":8081",
		LeaderElection: *leaderElect, LeaderElectionID: "resizeback", LeaderElectionNamespace: *namespace,
	})
	if err != nil {
		log.Error(err, "cannot create the manager")
		os.Exit(1)
	}
	r := &controller.PolicyReconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(),
		Namespace: *namespace, ClusterName: *clusterName, GitHubAPI: *githubAPI, Now: time.Now,
	}
	for _, name := range strings.Split(*resolvers, ",") {
		switch strings.TrimSpace(name) {
		case "argocd":
			r.Resolvers = append(r.Resolvers, controller.ArgoCD{Reader: mgr.GetAPIReader(), Namespace: *argoNS})
		case "":
		default:
			log.Error(nil, "unknown resolver", "name", name)
			os.Exit(1)
		}
	}
	if err := r.SetupWithManager(mgr); err != nil {
		log.Error(err, "cannot register the controller")
		os.Exit(1)
	}
	_ = mgr.AddHealthzCheck("healthz", healthz.Ping)
	_ = mgr.AddReadyzCheck("readyz", healthz.Ping)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager stopped")
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
