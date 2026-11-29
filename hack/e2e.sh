#!/usr/bin/env bash
# End-to-end check on a kind cluster: the manifests install, the image starts with the
# permissions it is given, a real VPA recommendation is read, a Kustomize overlay is rendered
# from this repository on GitHub, and a dry-run proposal is recorded and later removed.
# Nothing is pushed anywhere, so no credentials are needed.
#
# Usage: hack/e2e.sh        (needs kind, kubectl, helm and docker; about five minutes)
# shortcut: installs the latest metrics-server and VPA charts; pin versions if they break this
set -euo pipefail
cd "$(dirname "$0")/.."

cluster=resizeback-e2e
export KUBECONFIG="$(mktemp)"
cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		echo "--- FAILED: state for debugging"
		kubectl get resizepolicy,sourcebinding,resizeproposal,vpa -o wide || true
		kubectl get sourcebinding -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.conditions}{"\n"}{end}' || true
		kubectl -n resizeback-system logs deployment/resizeback --tail=50 || true
	fi
	kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
	rm -f "$KUBECONFIG"
	exit "$status"
}
trap cleanup EXIT

kind create cluster --name "$cluster"
helm install metrics-server metrics-server --repo https://kubernetes-sigs.github.io/metrics-server \
	-n kube-system --set 'args={--kubelet-insecure-tls}'
helm install vpa vertical-pod-autoscaler --repo https://kubernetes.github.io/autoscaler -n kube-system

docker build -t resizeback:dev .
kind load docker-image resizeback:dev --name "$cluster"
kubectl apply -f config/crd -f config/manager.yaml -f config/rbac
kubectl -n resizeback-system rollout status deployment/resizeback --timeout=180s

kubectl apply -k demo/kustomize/overlays/prod
kubectl apply -f config/demo/vpa.yaml
kubectl wait --for=condition=RecommendationProvided vpa/prod-web --timeout=10m

kubectl apply -f config/demo/policy.yaml
kubectl wait --for=jsonpath='{.status.lastRunTime}' resizepolicy/demo --timeout=5m

want=$'requests.cpu 400m 200m\nrequests.memory 400Mi 300Mi'
got=$(kubectl get resizeproposal prod-web -o jsonpath='{range .spec.changes[*]}{.field} {.from} {.to}{"\n"}{end}')
phase=$(kubectl get resizeproposal prod-web -o jsonpath='{.status.phase}')
ready=$(kubectl get sourcebinding prod-web -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
if [ "$got" != "$want" ] || [ "$phase" != DryRun ] || [ "$ready" != True ]; then
	echo "unexpected proposal: phase=$phase ready=$ready changes:"
	echo "$got"
	exit 1
fi
echo "ok: dry-run proposal recorded: $(echo "$got" | tr '\n' ';')"

# A preview that no longer holds is removed: with this threshold nothing is worth proposing.
kubectl patch resizepolicy demo --type merge -p '{"spec":{"thresholds":{"minChangePercent":99}}}'
kubectl wait --for=delete resizeproposal/prod-web --timeout=3m
echo "ok: stale dry-run proposal removed"
