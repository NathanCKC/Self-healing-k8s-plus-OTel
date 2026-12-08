#!/usr/bin/env bash
# Experiment 03: memory leak until OOMKill.
#
# Runs a steady k6 load, records a baseline, turns on the worker's leak, then turns it
# off again and records the recovery. Every phase change is printed with its time and
# saved to a timeline file. At the end of the leak phase, before the fix replaces the
# pods, it saves Kubernetes' view (describe, previous logs, events) and a heap profile
# of each worker pod. Observe and investigate in another terminal while it runs.
#
# Read a saved heap profile later with:
#   go tool pprof -top -inuse_space <LOG_DIR>/evidence/<pod>.heap.pb.gz
#
# Usage:   ./scripts/exp03-memory-leak.sh
# Options (environment variables):
#   BASELINE_MIN=5  INJECT_MIN=10  RECOVERY_MIN=3  LEAK_BYTES=4096  VUS=10
#   RECOVERY_MIN=0 skips the recovery phase (the leak is still removed when the script ends).
set -euo pipefail
cd "$(dirname "$0")/.."   # always run from the repo root

BASELINE_MIN=${BASELINE_MIN:-5}
INJECT_MIN=${INJECT_MIN:-10}
RECOVERY_MIN=${RECOVERY_MIN:-3}
LEAK_BYTES=${LEAK_BYTES:-4096}
VUS=${VUS:-10}

TOTAL_MIN=$((BASELINE_MIN + INJECT_MIN + RECOVERY_MIN + 2))   # +2: rollouts and margin
LOG_DIR=${LOG_DIR:-/tmp/exp03-$(date +%Y%m%d-%H%M%S)}
TIMELINE="$LOG_DIR/timeline.txt"

# ---------- helpers ----------

mark() {  # print a timestamped event and append it to the timeline
  echo "$(date +%T)  $*" | tee -a "$TIMELINE"
}

leak_is_on() {
  kubectl set env deployment/worker --list | grep -q '^WORKER_LEAK_BYTES='
}

status() {  # one snapshot of the worker pods: status, restarts, memory
  echo "---- $(date +%T)"
  kubectl get pods --no-headers | grep '^worker-' || true
  kubectl top pods --no-headers 2>/dev/null | grep '^worker-' || true
}

watch_for() {  # watch_for <seconds>: print a status snapshot every minute
  local end=$((SECONDS + $1))
  while (( SECONDS < end )); do
    status | tee -a "$LOG_DIR/status.log"
    local left=$((end - SECONDS))
    if (( left > 0 )); then
      sleep $(( left < 60 ? left : 60 ))
    fi
  done
}

collect_evidence() {  # save Kubernetes' view and heap profiles before the leaking pods are replaced
  local dir="$LOG_DIR/evidence"
  mkdir -p "$dir"
  mark "EVIDENCE: collecting into $dir"
  kubectl get pods -o wide > "$dir/pods.txt" 2>&1 || true
  kubectl get events --sort-by=.lastTimestamp > "$dir/events.txt" 2>&1 || true
  local p pf
  for p in $(kubectl get pods -o name | grep '^pod/worker-' | cut -d/ -f2); do
    kubectl describe pod "$p" > "$dir/$p.describe.txt" 2>&1 || true
    kubectl logs "$p" --previous > "$dir/$p.previous.log" 2>&1 || true   # the last OOMKilled instance
    kubectl logs "$p" --tail=200 > "$dir/$p.current.log" 2>&1 || true
    # Heap profile, through a temporary port-forward (local port 16060, so it won't clash with yours)
    kubectl port-forward "pod/$p" 16060:6060 >/dev/null 2>&1 &
    pf=$!
    sleep 2
    curl -sf "http://localhost:16060/debug/pprof/heap" -o "$dir/$p.heap.pb.gz" \
      || mark "EVIDENCE: heap profile failed for $p"
    kill "$pf" 2>/dev/null || true
    wait "$pf" 2>/dev/null || true
  done
  mark "EVIDENCE: done"
}

cleanup() {  # runs on every exit, including Ctrl+C and errors: never leave the leak on
  if leak_is_on; then
    mark "CLEANUP: removing WORKER_LEAK_BYTES"
    kubectl set env deployment/worker WORKER_LEAK_BYTES- >/dev/null
  fi
  kubectl delete pod k6 --ignore-not-found --wait=false >/dev/null
}

# ---------- pre-flight ----------

if leak_is_on; then
  echo "WORKER_LEAK_BYTES is already set. Remove it first:"
  echo "  kubectl set env deployment/worker WORKER_LEAK_BYTES-"
  exit 1
fi
if kubectl get pod k6 >/dev/null 2>&1; then
  echo "A k6 pod already exists. Remove it first:  kubectl delete pod k6"
  exit 1
fi

mkdir -p "$LOG_DIR"
trap cleanup EXIT

mark "Experiment 03 starting. Logs in $LOG_DIR"
mark "Plan: baseline ${BASELINE_MIN}m, leak ${INJECT_MIN}m (${LEAK_BYTES} B/job), recovery ${RECOVERY_MIN}m, ${VUS} VUs"

# ---------- load ----------

mark "LOAD: k6 starting (${VUS} VUs, ${TOTAL_MIN}m), output in $LOG_DIR/k6.log"
kubectl run k6 --rm -i --restart=Never --image=grafana/k6 -- \
  run -e VUS="$VUS" -e DURATION="${TOTAL_MIN}m" - \
  < deploy/load/k6-steady.js > "$LOG_DIR/k6.log" 2>&1 &
K6_PID=$!

# ---------- baseline ----------

mark "BASELINE: start (${BASELINE_MIN} min; ignore the first minute as warm-up)"
watch_for $((BASELINE_MIN * 60))
mark "BASELINE: end"

# ---------- inject ----------

mark "INJECT: setting WORKER_LEAK_BYTES=${LEAK_BYTES}"
kubectl set env deployment/worker WORKER_LEAK_BYTES="$LEAK_BYTES" >/dev/null
kubectl rollout status deployment/worker --timeout=180s
mark "INJECT: rollout finished, leak active"

sleep 5
if kubectl logs deployment/worker 2>/dev/null | grep -q "memory leak injection enabled"; then
  mark "INJECT: confirmed, 'memory leak injection enabled' found in the worker log"
else
  mark "INJECT: WARNING, no 'memory leak injection enabled' line in the worker log"
fi

watch_for $((INJECT_MIN * 60))
mark "INJECT: end"
collect_evidence   # must run before the fix: removing the leak replaces these pods

# ---------- recovery ----------

if (( RECOVERY_MIN > 0 )); then
  mark "FIX: removing WORKER_LEAK_BYTES"
  kubectl set env deployment/worker WORKER_LEAK_BYTES- >/dev/null
  kubectl rollout status deployment/worker --timeout=180s
  mark "FIX: rollout finished, leak off"
  watch_for $((RECOVERY_MIN * 60))
  mark "RECOVERY: end"
fi

# ---------- finish ----------

mark "Stopping k6"
kubectl delete pod k6 --ignore-not-found --wait=false >/dev/null
wait "$K6_PID" 2>/dev/null || true
mark "Done. Timeline: $TIMELINE"