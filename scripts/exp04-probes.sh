#!/usr/bin/env bash
# Experiment 04: health probes that depend on another service.
#
# Under a steady k6 load, the worker is taken down for OUTAGE_SEC three times, each time
# with a different gateway probe configuration:
#   A. correct probes           (liveness and readiness on /healthz)
#   B. liveness on /healthz/deep  (checks the worker)
#   C. readiness on /healthz/deep (checks the worker)
# After each outage the worker comes back and the gateway's recovery is watched.
# Timeline, status snapshots and evidence go to LOG_DIR. Observe in another terminal.
#
# Usage:   ./scripts/exp04-probes.sh
# Options: BASELINE_MIN=3 OUTAGE_SEC=90 RECOVER_SEC=180 VUS=10 SO=worker (KEDA ScaledObject name)
set -euo pipefail
cd "$(dirname "$0")/.."   # always run from the repo root

BASELINE_MIN=${BASELINE_MIN:-3}
OUTAGE_SEC=${OUTAGE_SEC:-90}
RECOVER_SEC=${RECOVER_SEC:-180}
VUS=${VUS:-10}
SO=${SO:-worker}

# baseline + 3 phases + ~1 min per rollout and margin
TOTAL_MIN=$(( BASELINE_MIN + (3 * (OUTAGE_SEC + RECOVER_SEC) + 59) / 60 + 5 ))
LOG_DIR=${LOG_DIR:-/tmp/exp04-$(date +%Y%m%d-%H%M%S)}
TIMELINE="$LOG_DIR/timeline.txt"

# ---------- helpers ----------

mark() { echo "$(date +%T)  $*" | tee -a "$TIMELINE"; }

available() {  # available <deployment>: number of available pods (0 if none)
  local n
  n=$(kubectl get deployment "$1" -o jsonpath='{.status.availableReplicas}')
  echo "${n:-0}"
}

desired() {  # desired <deployment>
  local n
  n=$(kubectl get deployment "$1" -o jsonpath='{.spec.replicas}')
  echo "${n:-0}"
}

status() {
  echo "---- $(date +%T)  gateway $(available gateway)/$(desired gateway) available, worker $(available worker)/$(desired worker)"
  kubectl get pods --no-headers | grep '^gateway-' || true
}

wait_until() {  # wait_until <timeout seconds> <command...>: poll every 2 s
  local end=$((SECONDS + $1))
  shift
  until "$@"; do
    (( SECONDS >= end )) && return 1
    sleep 2
  done
}

worker_gone()     { [[ $(available worker) -eq 0 ]]; }
worker_back()     { [[ $(available worker) -ge 1 ]]; }
gateway_healthy() { local d; d=$(desired gateway); [[ $d -gt 0 && $(available gateway) -eq $d ]]; }

worker_down() {
  kubectl annotate scaledobject "$SO" autoscaling.keda.sh/paused-replicas="0" --overwrite >/dev/null
  wait_until 120 worker_gone || mark "WARNING: worker pods still available after 120 s"
}

worker_up() {
  kubectl annotate scaledobject "$SO" autoscaling.keda.sh/paused-replicas- >/dev/null 2>&1 || true
  wait_until 180 worker_back || mark "WARNING: no worker pod available after 180 s"
}

patch_probe() {  # patch_probe <livenessProbe|readinessProbe> <path>
  kubectl patch deployment gateway --type=json -p \
    "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/$1/httpGet/path\",\"value\":\"$2\"}]" >/dev/null
  kubectl rollout status deployment/gateway --timeout=180s
}

restore_gateway() {  # the probe paths are in the manifest, so apply puts them back
  kubectl apply -f deploy/k8s/gateway.yaml >/dev/null
  kubectl rollout status deployment/gateway --timeout=300s
}

watch_recovery() {  # watch_recovery <seconds>: snapshots every 15 s, mark when the gateway is fully back
  local end=$((SECONDS + $1)) recovered=0
  while (( SECONDS < end )); do
    status | tee -a "$LOG_DIR/status.log"
    if (( ! recovered )) && gateway_healthy; then
      mark "  gateway fully available again"
      recovered=1
    fi
    local left=$((end - SECONDS))
    if (( left > 0 )); then
      sleep $(( left < 15 ? left : 15 ))
    fi
  done
  (( recovered )) || mark "  gateway NOT fully available after ${1}s"
}

evidence() {  # evidence <phase>: save Kubernetes' view of the gateway
  local dir="$LOG_DIR/evidence/$1"
  mkdir -p "$dir"
  kubectl get pods -o wide > "$dir/pods.txt" 2>&1 || true
  kubectl get events --sort-by=.lastTimestamp > "$dir/events.txt" 2>&1 || true
  local p
  for p in $(kubectl get pods -o name | grep '^pod/gateway-' | cut -d/ -f2); do
    kubectl describe pod "$p" > "$dir/$p.describe.txt" 2>&1 || true
    kubectl logs "$p" --previous > "$dir/$p.previous.log" 2>&1 || true
  done
  mark "  evidence saved in $dir"
}

outage() {  # outage <phase name>
  mark "$1: worker DOWN (paused at 0 replicas for ${OUTAGE_SEC}s)"
  worker_down
  mark "$1: worker has no available pods"
  local end=$((SECONDS + OUTAGE_SEC))
  while (( SECONDS < end )); do
    status | tee -a "$LOG_DIR/status.log"
    local left=$((end - SECONDS))
    if (( left > 0 )); then
      sleep $(( left < 15 ? left : 15 ))
    fi
  done
  evidence "$1-outage"
  mark "$1: worker UP (KEDA resumed)"
  worker_up
  mark "$1: worker available again"
  watch_recovery "$RECOVER_SEC"
  evidence "$1-recovery"
}

cleanup() {  # runs on every exit: worker back, gateway back to the manifest, k6 gone
  kubectl annotate scaledobject "$SO" autoscaling.keda.sh/paused-replicas- >/dev/null 2>&1 || true
  kubectl apply -f deploy/k8s/gateway.yaml >/dev/null 2>&1 || true
  kubectl delete pod k6 --ignore-not-found --wait=false >/dev/null 2>&1 || true
  mark "CLEANUP: KEDA resumed, gateway manifest re-applied, k6 removed"
}

# ---------- pre-flight ----------

kubectl get scaledobject "$SO" >/dev/null || { echo "ScaledObject '$SO' not found (set SO=<name>)"; exit 1; }
if kubectl get pod k6 >/dev/null 2>&1; then
  echo "A k6 pod already exists. Remove it first:  kubectl delete pod k6"
  exit 1
fi
probes=$(kubectl get deployment gateway -o jsonpath='{.spec.template.spec.containers[0].livenessProbe.httpGet.path} {.spec.template.spec.containers[0].readinessProbe.httpGet.path}')
if [[ $probes != "/healthz /healthz" ]]; then
  echo "Gateway probes are '$probes', expected '/healthz /healthz'. Re-apply deploy/k8s/gateway.yaml first."
  exit 1
fi

mkdir -p "$LOG_DIR"
trap cleanup EXIT
mark "Experiment 04 starting. Logs in $LOG_DIR"
mark "Plan: baseline ${BASELINE_MIN}m, then 3 outages of ${OUTAGE_SEC}s, each followed by ${RECOVER_SEC}s of recovery"

# ---------- load ----------

mark "LOAD: k6 starting (${VUS} VUs, ${TOTAL_MIN}m), output in $LOG_DIR/k6.log"
kubectl run k6 --rm -i --restart=Never --image=grafana/k6 -- \
  run -e VUS="$VUS" -e DURATION="${TOTAL_MIN}m" - \
  < deploy/load/k6-steady.js > "$LOG_DIR/k6.log" 2>&1 &
K6_PID=$!

mark "BASELINE: start (${BASELINE_MIN} min)"
sleep $((BASELINE_MIN * 60))
mark "BASELINE: end"

# ---------- phase A: correct probes ----------

mark "PHASE A: probes on /healthz (correct)"
outage "A"

# ---------- phase B: liveness checks the worker ----------

mark "PHASE B: setting liveness to /healthz/deep"
patch_probe livenessProbe /healthz/deep
mark "PHASE B: rollout finished"
outage "B"
mark "PHASE B: restoring the gateway manifest"
restore_gateway
mark "PHASE B: restored"

# ---------- phase C: readiness checks the worker ----------

mark "PHASE C: setting readiness to /healthz/deep"
patch_probe readinessProbe /healthz/deep
mark "PHASE C: rollout finished"
outage "C"
mark "PHASE C: restoring the gateway manifest"
restore_gateway
mark "PHASE C: restored"

# ---------- finish ----------

mark "Stopping k6"
kubectl delete pod k6 --ignore-not-found --wait=false >/dev/null
wait "$K6_PID" 2>/dev/null || true
mark "Done. Timeline: $TIMELINE"
