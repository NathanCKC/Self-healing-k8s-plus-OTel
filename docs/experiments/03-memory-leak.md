# Experiment 03: Memory leak in the worker

## Summary

A deliberate memory leak (4 KiB kept forever per successful job) made each worker container reach its 64 MiB memory limit in about three minutes. The kernel killed it with SIGKILL (`OOMKilled`, exit code 137), Kubernetes restarted it in the same pod, and the cycle repeated: 5 OOMKills across the 2 worker pods in 10 minutes, with growing restart delays (`CrashLoopBackOff`).

Users saw short error spikes (0.2–0.7%) at each crash: requests in progress on the killed container failed with 502. Latency and throughput barely changed, and the application's own metrics hardly showed the problem. Container memory, restart counts and available pods showed it clearly, and a heap profile pointed straight to the leaking function. Removing the leak stopped the crashes immediately.

## Setup

| Item | Value |
|---|---|
| Cluster | kind, single node (`lab`) |
| Gateway | 4 pods (HPA), CPU limit 200m |
| Worker | 2 pods (KEDA minimum), memory limit 64 MiB, 50–200 ms of work per job |
| Load | k6 in the cluster, closed model, 10 VUs, ~80 req/s |
| New observability | kube-state-metrics (restarts, termination reasons, available pods); pprof on the worker (`localhost:6060`) |
| Run | [`scripts/exp03-memory-leak.sh`](../../scripts/exp03-memory-leak.sh): 5 min baseline, 10 min leak, 3 min recovery |

### Fault injection

The worker has a fault-injection switch, off by default. When `WORKER_LEAK_BYTES` is set, every successful job allocates a buffer of that size, writes to every byte (so the memory becomes resident), and keeps a reference to it forever:

```go
// leak keeps a buffer that is never freed, to simulate a memory leak.
func (wk *worker) leak() {
	b := make([]byte, wk.leakBytes)
	for i := range b {
		b[i] = byte(i) // write to the buffer, so its pages become resident memory
	}
	wk.leakMu.Lock()
	wk.leaked = append(wk.leaked, b) // the reference that the GC can never clear
	wk.leakMu.Unlock()
}
```

```bash
kubectl set env deployment/worker WORKER_LEAK_BYTES=4096   # inject
kubectl set env deployment/worker WORKER_LEAK_BYTES-       # remove (kubectl apply would not remove it)
```

## Background

- **Memory is incompressible.** A container over its CPU limit is slowed down (Experiment 02). A container over its memory limit is **killed** by the kernel's OOM killer with SIGKILL. Kubernetes reports `OOMKilled` with exit code 137 (128 + signal 9) and restarts the container inside the same pod.
- **SIGKILL can't be handled.** The worker's graceful shutdown (stop accepting requests, finish in-flight ones, flush telemetry) never runs. Requests in progress are cut off, and telemetry still buffered in the process is lost.
- **Go's garbage collector and the limit.** With the default `GOGC=100`, the heap may grow to about twice the live data before the next collection. Go does not set its memory limit (`GOMEMLIMIT`) from the container's limit, so the GC does not try harder as the container approaches 64 MiB.
- **Restart back-off.** When a container keeps crashing, the kubelet waits longer before each restart (10 s, 20 s, 40 s, ...): `CrashLoopBackOff`.

## Predictions

Written before the leak was injected.

1. The worker's memory will climb to the limit, drop when the container is killed, and repeat.
2. The pod will keep its name: the container is killed (exit code 137) and restarted.
3. Users will see 502 or 504 errors while a worker is killed or restarting. Both workers leak at the same rate, so they may crash at the same time.
4. There will be no "shutting down" log line, because SIGKILL doesn't allow a graceful shutdown.
5. The crash will show up in the request rate, error ratio and memory panels, and maybe in latency.
6. More replicas would not fix it, because the fault is in the code. Scaling up would probably make it worse.

## Timeline (local time)

| Time | Event |
|---|---|
| 18:43:26 | Load started (k6, 10 VUs); workers `865794bfd8-9vjlm`, `865794bfd8-kh9vp` |
| 18:48:26 | Baseline ends; `WORKER_LEAK_BYTES=4096` set |
| 18:48:36 | Rollout finished; leaking workers `fb8f9fd88-lbvg6`, `fb8f9fd88-cwxh7` |
| 18:50:24 | Heap profile of a worker: 21 MB held by `leak()` |
| 18:51:30 | `lbvg6` OOMKilled (1st), restarted immediately |
| ~18:52:20 | `cwxh7` OOMKilled (1st), restarted immediately |
| 18:54:35 | Heap profile: 24 MB held by `leak()` |
| 18:55:09 | `lbvg6` OOMKilled (2nd), `CrashLoopBackOff` ~10 s before restart |
| ~18:56:10 | `cwxh7` OOMKilled (2nd), `CrashLoopBackOff` ~10 s |
| ~18:58:20 | `lbvg6` OOMKilled (3rd), `CrashLoopBackOff` ~20 s |
| 18:58:44 | Leak removed (`WORKER_LEAK_BYTES-`) |
| 18:58:48 | Rollout finished; new workers `865794bfd8-6mvpr`, `865794bfd8-tbxdk` |
| 19:01:49 | Load ended; no further restarts |

Times marked `~` are derived from pod ages in `kubectl get pods -w`.

## Baseline

| Signal | Value |
|---|---|
| Request rate | ~80 req/s |
| Gateway latency (p50 / p95 / p99) | ~140 / ~239 / ~248 ms |
| Worker memory | ~8 MiB per pod |
| Errors | none |
| Restarts | none |

## Symptoms

![Worker memory per container instance](images/03-memory-per-instance.png)

![Restarts and available worker pods](images/03-restarts-and-available.png)

- **Memory:** each worker container instance grew from ~8 MiB to just under 64 MiB in about 3–3.5 minutes, then disappeared and was replaced by a new instance starting at ~8 MiB.
- **Restarts:** 3 for `lbvg6` and 2 for `cwxh7` in 10 minutes. From the second crash on, each pod passed through `CrashLoopBackOff` before running again.
- **Available worker pods** dropped from 2 to 1 during the later restarts (around 18:55, 18:56:30 and 18:59). The first restarts happened immediately and were too short to show up at a 15 s scrape interval. The count never reached 0.
- **Errors:** short spikes of 0.2–0.7% at each crash.
- **The surviving pod** reached 10 jobs in flight, its full concurrency limit, while the other pod was down.
- **Request rate** stayed at 75–85 req/s, with a dip to ~55 req/s around 18:58–18:59.
- **Latency** did not change measurably.
- **Errors during the rollouts** (18:48:36 and 18:58:48) are not caused by the leak; see [Follow-up](#follow-up).

## Investigation

1. **Restarts and available pods** showed that the worker containers were restarting about every 3–4 minutes.
2. **`kubectl describe pod`** gave the reason:
   ```
   Last State:     Terminated
     Reason:       OOMKilled
     Exit Code:    137
     Started:      Tue, 08 Dec 2026 18:51:31 +0700
     Finished:     Tue, 08 Dec 2026 18:55:09 +0700
   ```
3. **Container memory** per instance showed a steady climb up to the limit, which points to a leak rather than a sudden spike.
4. **A heap profile** (`go tool pprof -top -inuse_space` through `kubectl port-forward`) showed where the memory was held:
   ```
   Time: 2026-12-08 18:54:35 +07
   Showing nodes accounting for 26758.86kB, 100% of 26758.86kB total
         flat  flat%   sum%        cum   cum%
   24158.12kB 90.28% 90.28% 24158.12kB 90.28%  main.(*worker).leak
   ```
   An earlier profile at 18:50:24 showed the same function at 93% (21 MB). In both, one function held nine tenths of the live heap.
5. **A trace of a failed request** showed what users experienced: the gateway returned **502** after 316 ms, and its call to the worker failed with `error.type = *net.OpError`. The worker was killed halfway through the job, so the connection was reset.

![A request that failed when its worker was killed](images/03-trace-502.png)


## Why the numbers came out this way

- **Leak rate.** Each pod handled about 40 jobs/s: 40 × 4 KiB ≈ 160–175 KB/s. The first profile, two minutes after injection, showed 21 MB in `leak()`, which matches.
- **Killed at half the limit.** The containers were killed with only ~25–30 MB of leaked data. With `GOGC=100`, the heap is allowed to grow to about twice the live data, so ~30 MB of live data plus its GC headroom reaches 64 MiB.
- **Growing downtime.** The first restart of each pod was immediate; the next ones waited 10 s, then 20 s (`CrashLoopBackOff`). Every crash took the pod out of service for longer than the one before.
- **No simultaneous crash.** Both pods leaked, but at slightly different rates because their share of traffic differed, so they crashed about a minute apart and one pod was always available. With an even split, they would have crashed together.

## Dashboard pitfall: memory above the limit

The first version of the memory panel showed the worker at up to **128 MiB**, twice its limit, which looked like memory climbing past the limit after an OOMKill. That is impossible: the kernel enforces the limit strictly.

The panel summed memory per pod:

```promql
sum by (pod) (container_memory_working_set_bytes{namespace="default", container="worker"})
```

After a container is killed, the kubelet keeps the dead instance (that is what `kubectl logs --previous` reads), and cAdvisor keeps reporting its last value next to the new instance. Both series have the same `pod` and `container` labels, so the sum adds a frozen ~64 MiB to the new instance. The 128 MiB plateau is exactly 2 × 64 MiB.

Showing each container instance as its own series gives the correct picture: every instance rises to just under the limit and ends.

```promql
container_memory_working_set_bytes{namespace="default", container="worker"}   # legend: {{pod}} {{id}}
```

After a kill, the dead instance's line stays flat at its last value for a few minutes. That flat part is not live memory.

## Root cause

`worker.leak()` kept a 4 KiB buffer for every successful job and never released it. At ~40 jobs/s per pod, the live heap grew by ~170 KB/s. With the GC's default headroom, each container reached its 64 MiB limit after about 3–3.5 minutes and was killed by the kernel's OOM killer. Restarting the container freed the memory but did not fix the code, so the cycle repeated until the leak was removed.

## Fix and verification

`WORKER_LEAK_BYTES` was removed at 18:58:44, and the rollout finished at 18:58:48. The new worker pods (`6mvpr`, `tbxdk`) stayed at ~8 MiB with no restarts until the load ended at 19:01:49.

The restart counters of the old pods did not go back to 0: they count for the lifetime of a pod, which is why alerts should use `increase(...)` over a time window, not the raw value.

## Predictions vs reality

| # | Prediction | Result |
|---|---|---|
| 1 | Memory climbs to the limit, drops, repeats | True. For each container instance. The first dashboard query hid it (see [Dashboard pitfall](#dashboard-pitfall-memory-above-the-limit)) |
| 2 | Same pod name, exit code 137 | True. Reason `OOMKilled`, exit code 137, same pod. The SIGKILL comes from the kernel's OOM killer; Kubernetes restarts the container, not the pod |
| 3 | 502 or 504 errors; both pods may crash together | True 502s (connection reset), no 504s. The pods crashed about a minute apart, so at least one was always available |
| 4 | No "shutting down" line | <!-- TODO: confirm from the previous logs --> |
| 5 | Visible in rate, errors, memory, maybe latency | Partly. The application's own metrics showed only small error spikes and a short dip in rate; latency did not change. The clear signals came from outside the application: container memory, restarts and available pods |
| 6 | More replicas wouldn't fix it and could make it worse | Not a fix, correct. But more replicas would **delay** each crash (fewer jobs per pod, so a slower leak) and reduce the share of traffic affected by each one. KEDA did not scale here: the in-flight count stayed under its threshold |

## What would have caught it sooner

- **Memory as a share of the limit:** an alert above ~85% would have fired about 30–60 s before each kill, with the first one about 2.5 minutes after the injection.
- **Restarts with their reason:** an alert on any restart in the last 10 minutes, labelled with `OOMKilled`:
  ```promql
  increase(kube_pod_container_status_restarts_total{namespace="default"}[10m]) > 0
    * on (namespace, pod, container) group_left (reason)
  kube_pod_container_status_last_terminated_reason{namespace="default"}
  ```
- **Continuous profiling** (for example Pyroscope): heap profiles collected all the time, so the leaking function can be found even after the process is gone.
- **Evidence that outlives the pods:** container logs and `kubectl describe` disappear when a pod is replaced, and Prometheus loses its history when its own pod restarts (it has no persistent storage in this setup). Central log storage and persistent metrics storage would keep the evidence.

## Lessons

1. **A memory limit kills; a CPU limit slows down.** Memory can't be taken back later, so the kernel ends the process.
2. **SIGKILL skips graceful shutdown.** In-flight requests failed with 502, and buffered telemetry from the killed instance was lost.
3. **A restart hides a leak instead of fixing it.** Each restart freed the memory, so the service kept working in a three-minute cycle. Without restart and memory signals, this could run unnoticed for a long time.
4. **Each crash costs more than the last.** `CrashLoopBackOff` increases the delay before every restart.
5. **Leaks affect every replica.** Redundancy protected users here only because the pods happened to crash a minute apart.
6. **Go's GC uses headroom.** The containers were killed with less than half the limit in live data, because `GOGC=100` lets the heap grow to twice the live data.
7. **The application's own metrics can miss this kind of fault.** The signals that mattered (memory, restarts, termination reason, available pods) came from cAdvisor and kube-state-metrics.
8. **`sum by (pod)` over container metrics double-counts after restarts.** A dead container instance keeps being reported next to the new one.
9. **Profiles point to the code.** Metrics showed that memory grew; the heap profile showed which function held it.

## Follow-up

- Make rollouts zero-downtime: both rollouts caused short error spikes. A `preStop` hook that waits a few seconds would let the endpoint be removed before the shutdown starts.
- Add the memory and restart alerts above.
- Optional: repeat with `GOMEMLIMIT` set below the limit, and observe the GC's CPU use and throttling before each kill.