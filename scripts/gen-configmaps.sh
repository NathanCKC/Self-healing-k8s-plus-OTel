#!/usr/bin/env bash
# Regenerates the observability ConfigMaps from their source files.
set -euo pipefail
cd "$(dirname "$0")/.."   # always run from the repo root

SRC=deploy/observability
OUT=deploy/k8s/observability

gen() {  # gen <configmap name> <output file> <--from-file args...>
  local name=$1 out=$2
  shift 2
  kubectl create configmap "$name" -n observability "$@" \
    --dry-run=client -o yaml > "$OUT/$out.tmp"
  mv "$OUT/$out.tmp" "$OUT/$out"
}

gen otel-collector-config      otel-collector-config.yaml      --from-file=config.yaml="$SRC/otel-collector.yaml"
gen prometheus-config          prometheus-config.yaml          --from-file=prometheus.yml="$SRC/prometheus-k8s.yml"
gen grafana-datasources        grafana-datasources.yaml        --from-file=datasources.yaml="$SRC/grafana/datasources.yaml"
gen grafana-dashboard-provider grafana-dashboard-provider.yaml --from-file=dashboards.yaml="$SRC/grafana/dashboards.yaml"
gen grafana-dashboards         grafana-dashboards.yaml         --from-file=services-dashboard.json="$SRC/grafana/services-dashboard.json"
