#!/usr/bin/env bash
# Measures values key detection on public Helm charts with their default values.
# Usage: hack/survey.sh [work directory]
set -uo pipefail
cd "$(dirname "$0")/.."
work=${1:-$(mktemp -d)}
go build -o "$work/resizeback" ./cmd/resizeback || exit 1

charts="
ingress-nginx https://kubernetes.github.io/ingress-nginx
cert-manager https://charts.jetstack.io
argo-cd https://argoproj.github.io/argo-helm
grafana https://grafana.github.io/helm-charts
prometheus https://prometheus-community.github.io/helm-charts
kube-prometheus-stack https://prometheus-community.github.io/helm-charts
metrics-server https://kubernetes-sigs.github.io/metrics-server
external-dns https://kubernetes-sigs.github.io/external-dns
podinfo https://stefanprodan.github.io/podinfo
traefik https://traefik.github.io/charts
external-secrets https://charts.external-secrets.io
kyverno https://kyverno.github.io/kyverno
cilium https://helm.cilium.io
vault https://helm.releases.hashicorp.com
keda https://kedacore.github.io/charts
harbor https://helm.goharbor.io
jenkins https://charts.jenkins.io
velero https://vmware-tanzu.github.io/helm-charts
loki https://grafana.github.io/helm-charts
vertical-pod-autoscaler https://cowboysysop.github.io/charts
"
echo "$charts" | while read -r name repo; do
  [ -z "$name" ] && continue
  dir="$work/$name"; mkdir -p "$dir"   # each downloaded chart gets its own directory
  # shortcut: takes the first version listed in index.yaml (usually the latest); take versions as arguments to pin them
  url=$(curl -fsSL "$repo/index.yaml" 2>/dev/null | grep -oE "[^ \"']*\b$name-v?[0-9][^ \"'/]*\.tgz" | head -1)
  case "$url" in "") echo "FETCH-FAIL $name"; continue;; http*) ;; *) url="$repo/$url";; esac
  curl -fsSL -o "$dir/chart.tgz" "$url" || { echo "FETCH-FAIL $name"; continue; }
  "$work/resizeback" detect -chart "$dir/chart.tgz" > "$dir/out.txt" 2> "$dir/err.txt" \
    && echo "$name $(tail -1 "$dir/out.txt") $(basename "$url")" \
    || echo "ERROR $name $(head -c 200 "$dir/err.txt")"
done
echo "details: $work/*/out.txt"
