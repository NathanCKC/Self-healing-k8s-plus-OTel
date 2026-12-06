# Experiment 01: Network latency on one worker pod

## Summary

A 300 ms network delay on one of the two worker pods doubled the gateway's p95 latency and more than halved throughput, without producing a single error. The worker's own metrics stayed flat; distributed traces showed where the time went and which pod was responsible.

Raising the delay to 2000 ms made that pod fail its health checks. Kubernetes removed it from service and its container restarted repeatedly until it reached `CrashLoopBackOff`. Users saw about one minute of errors (peak 0.23%), then normal latency, while the service quietly ran on half its worker capacity. After the fault was removed, the recovered pod received no traffic, because the gateway's keep-alive connections stayed on the other pod.

## Setup

| Item | Value |
|---|---|
| Cluster | kind, single node (`lab`) |
| Gateway | 2 pods; HTTP client timeout 2 s |
| Worker | 2 pods (KEDA minimum); 50–200 ms of work per request |
| Probes (worker) | readiness: period 5 s, timeout 1 s, failure threshold 2; liveness: period 10 s, timeout 1 s, failure threshold 3 |
| Load | k6 in the cluster, closed model, 5 VUs, no think time |
| Observability | OpenTelemetry → Collector → Prometheus / Grafana (metrics), Jaeger (traces) |

### Fault injection

The worker image is distroless (no shell, no `tc`), so the fault was injected from an **ephemeral debug container**. It shares the pod's network namespace, and the `netadmin` profile grants the `NET_ADMIN` capability needed to change the queueing discipline:

```bash
# Part A: delay every packet leaving the pod by 300 ms
kubectl debug -it worker-9df849c9-wrs6t --image=nicolaka/netshoot --profile=netadmin -- \
  tc qdisc add dev eth0 root netem delay 300ms

# Part B: increase the delay to 2000 ms
kubectl debug -it worker-9df849c9-wrs6t --image=nicolaka/netshoot --profile=netadmin -- \
  tc qdisc change dev eth0 root netem delay 2000ms

# Remove the fault
kubectl debug -it worker-9df849c9-wrs6t --image=nicolaka/netshoot --profile=netadmin -- \
  tc qdisc del dev eth0 root
```

netem only affects **outgoing** packets, so this delays the worker's **responses**. The qdisc belongs to the pod's network namespace, not to any container: it survives container restarts and disappears only when it is deleted or the pod is replaced.

## Baseline

| Signal | Value |
|---|---|
| Request rate (gateway and worker) | 35–43 req/s |
| Gateway HTTP p95 | ~239 ms |
| Worker HTTP p95 | ~239 ms |
| Worker job p95 | ~194 ms |
| Errors | none |
| Traffic per worker pod (Part A run) | `wrs6t` ~30 req/s, `429lh` ~8 req/s |

The uneven split between the two worker pods is expected: the gateway reuses keep-alive connections, and each connection stays on the pod it was first routed to.

## Predictions

Written before each fault was injected.

**Part A (300 ms):**

1. Gateway p95 will rise; worker job p95 will not.
2. The request rate will rise at first, then fall because of the added latency.
3. No errors: 300 ms is well below the gateway's 2 s timeout.
4. In a slow trace, the gateway's span will grow while the worker's span stays the same.
5. The readiness probe (1 s timeout) will still pass.

**Part B (2000 ms):** the delay exceeds both probe timeouts, so the pod will restart a few times, reach `CrashLoopBackOff`, and not recover until the fault is removed.

## Part A: 300 ms delay

### Timeline (local time)

| Time | Event |
|---|---|
| 19:15:00 | Load started (k6, 5 VUs) |
| 19:19:00 | 300 ms delay injected on `worker-9df849c9-wrs6t` |
| 19:19:30 | Request rate starts to fall on both services |
| 19:19:45 | Request rate at ~24 req/s |
| 19:20:15 | Request rate settles at ~17 req/s |
| 19:20:30 | Gateway p95 at 322 ms and still rising |
| 19:24:00 | Gateway p95 levels off at ~480 ms |
| 19:30:00 | Load ends; no further changes |

<!-- TODO: screenshot of the Grafana dashboard, 19:15–19:30 -->
![Grafana dashboard during Part A](images/01-part-a-dashboard.png)

### Symptoms

- **Request rate** fell from ~40 to ~17 req/s on both services.
- **Gateway p95** rose from ~239 ms to ~480 ms. The gateway's p50 roughly doubled as well.
- **Worker HTTP p95 and worker job p95 did not change.**
- **No errors.**
- **Traffic per pod:** `wrs6t` fell from ~30 to ~10 req/s; `429lh` stayed at ~8 req/s.
- **In-flight on `wrs6t` fell from 4 to about 1**, even though users were now waiting longer on it.

### Investigation

1. **No errors** meant both services were still answering correctly. The problem was speed, not failure.
2. **Gateway latency rose while worker latency and job duration stayed flat.** The worker was doing its work as fast as before, so the extra time was being spent *between* the gateway and the worker.
3. **Jaeger, service `gateway`, minimum duration 400 ms.** In every slow trace, the gateway's client span was about 300 ms longer than the worker's server span. The worker span's `k8s.pod.name` attribute was always `worker-9df849c9-wrs6t`. Fast traces were served by `429lh`.

<!-- TODO: screenshot of a slow trace, showing the gap between the client span and the worker span -->
![Slow trace: the gateway waits ~300 ms longer than the worker works](images/01-part-a-slow-trace.png)

### Why the numbers came out this way

- **Throughput.** In a closed model, throughput = VUs ÷ average latency. Before the fault: 5 ÷ 0.125 s ≈ 40 req/s. With about half of the requests taking 300 ms longer, the average latency becomes 0.5 × 125 + 0.5 × 425 = 275 ms, so 5 ÷ 0.275 s ≈ 18 req/s, which matches the ~17 req/s measured. In a closed system, extra latency shows up as **lower throughput**, never as a spike.
- **p95.** Slow requests took 50–200 ms of work plus 300 ms of network, i.e. 350–500 ms. The p95 falls near the top of that range.
- **The worker couldn't see the delay.** The worker only measures time inside its handler. The 300 ms is spent after the handler returns, while the response waits in the netem queue. That is also why `wrs6t`'s in-flight count went *down*: it finished each job just as fast, but received fewer of them.
- **Detection delay.** The request rate panel reacted within 30 s, while the p95 panel took about 4 minutes to level off. The panels use different `rate()` windows: a wider window smooths out noise but reacts more slowly.

## Part B: 2000 ms delay

The Part A fault had been removed before this run; the baseline matched Part A's (~40 req/s, gateway p95 ~239 ms, no errors). This time the traffic split was `wrs6t` ~25 req/s and `429lh` ~15 req/s.

### Timeline (local time)

| Time | Event |
|---|---|
| 20:30:00 | Load started (k6, 5 VUs) |
| 20:35:00 | Delay on `worker-9df849c9-wrs6t` raised to 2000 ms |
| 20:35:00 | `wrs6t`'s traffic and in-flight drop towards 0; `429lh` takes over |
| 20:35:45 | Error ratio peaks at 0.23%, then returns to 0 within about a minute |
| 20:35–20:40 | `wrs6t` fails its probes, restarts repeatedly and enters `CrashLoopBackOff` |
| 20:40:00 | Fault removed (`tc qdisc del dev eth0 root`) |
| ~20:43 | `wrs6t` Ready again (7 restarts in total) |
| 20:41–20:45 | No change on the dashboard: `wrs6t` receives no traffic |

<!-- TODO: screenshot of the Grafana dashboard, 20:30–20:45 -->
![Grafana dashboard during Part B](images/01-part-b-dashboard.png)

<!-- TODO: screenshot of `kubectl get pods -w` showing the restarts and CrashLoopBackOff -->
![wrs6t restarting until CrashLoopBackOff](images/01-part-b-pods.png)

### Symptoms

- **Errors:** a short burst, peaking at 0.23%, then none.
- **Request rate and gateway p95 returned to the baseline** (~40 req/s, ~239 ms).
- **All traffic moved to `429lh`** (~40 req/s, 5 in flight). `wrs6t` received none.
- **`wrs6t` restarted repeatedly** and reached `CrashLoopBackOff`. None of this was visible on the dashboard; it was only found with `kubectl get pods -w`.

### Investigation

1. The per-pod traffic and in-flight panels showed `wrs6t` doing no work while `429lh` handled twice its usual share, pointing at `wrs6t`.
2. `kubectl get pods -w` showed `wrs6t` restarting and entering `CrashLoopBackOff`.
3. The dashboard could not show *why* the pod stopped receiving traffic, or whether it had recovered.

### What happened, step by step

1. **The first seconds:** requests already on their way to `wrs6t` waited more than 2 s, the gateway's client timeout fired, and users got **504** responses. These were the 0.23% errors.
2. **Readiness failed twice** (5 s period × threshold 2), and Kubernetes removed `wrs6t` from the `worker` Service's endpoints.
3. **Removing an endpoint only affects new connections.** iptables chooses the destination pod when a connection is opened, so existing keep-alive connections to `wrs6t` stayed open. What actually moved the traffic was the **timeouts**: when a request times out, Go's HTTP client closes that connection, and its replacement was routed to the only remaining endpoint, `429lh`.
4. **Liveness failed three times, and the container was restarted.** The restart could not help: the fault lives in the pod's network namespace, which outlives the container. The probes kept failing, and the pod entered `CrashLoopBackOff`.
5. **Users were protected by readiness, not by the restarts.** Once `wrs6t` was out of the endpoints, every request went to the healthy pod.

## Root cause

A netem qdisc on `wrs6t`'s `eth0` delayed every packet leaving the pod.

- **Part A (300 ms):** every response from `wrs6t` arrived 300 ms late. That stayed below every timeout, so the fault only showed up as latency.
- **Part B (2000 ms):** the delay exceeded the probes' 1 s timeout. Readiness took the pod out of service, and liveness restarted its container over and over, which could not fix a fault in the pod's network namespace.

## Fix and verification

The fault was removed with `tc qdisc del dev eth0 root` at 20:40. `wrs6t` became Ready again after its next restart, but it **received no traffic** for the rest of the run, and the dashboard did not change.

Under steady load, the gateway's pooled connections to `429lh` never sit idle long enough to close, so no new connection is ever routed to `wrs6t`. The recovered pod stays idle until the gateway opens new connections, for example after the gateway restarts.

## Predictions vs reality

| # | Prediction | Result |
|---|---|---|
| A1 | Gateway p95 rises, worker job p95 doesn't | True, Correct |
| A2 | Request rate rises first, then falls | False, No rise. In a closed model, slower responses can only lower the rate. It fell straight away, from ~40 to ~17 req/s |
| A3 | No errors | True, Correct |
| A4 | The gateway's span grows, the worker's doesn't | True, Correct: a ~300 ms gap between the client span and the server span |
| A5 | Readiness still passes at 300 ms | True, Correct |
| B | Restarts, then `CrashLoopBackOff`, no recovery until the fix | True, Correct |

**Not predicted:**

- In Part B, users were barely affected: readiness moved all traffic to the healthy pod within about a minute.
- After the fix, the recovered pod received no traffic, because of keep-alive connections.
- `wrs6t`'s panels showed *no data* rather than zero. A newly started worker process exports no job or in-flight metrics until it handles its first request.

## What would have caught it sooner

- **Time lost between services:** the difference between the gateway's latency and the worker's latency. An alert when it exceeds about 100 ms would have caught Part A directly.
- **A Ready pod receiving no traffic:** an imbalance in each pod's share of requests would have flagged Part B, and the missing rebalancing after the fix.
- **Restarts and readiness state:** Part B's restarts were invisible on the dashboard. This needs container and cluster-state metrics, which this setup does not collect yet (planned for the next experiment).
- **Capacity:** during Part B, one worker pod out of two served all traffic, and KEDA saw no reason to scale. A signal such as "Ready pods ÷ desired pods" would have shown the lost capacity.

## Lessons

1. **Server-side metrics can't see network time.** The worker's metrics looked healthy throughout Part A. The time lost on the network only shows up on the client side, or as the gap between client and server spans in a trace.
2. **In a closed system, latency shows up as lower throughput, not errors.** A 300 ms delay cut throughput by more than half without a single error.
3. **Readiness protects users; liveness restarts can't fix what's outside the container.** Restarting a container doesn't help with a problem in the pod's network namespace or in a dependency.
4. **Removing an endpoint doesn't move existing connections.** Traffic moved only because timeouts closed the connections. After recovery, keep-alive connections kept the healthy pod idle.
5. **No data is not zero.** A panel that shows nothing can mean an idle pod or a dead one. The dashboard could not tell which.
6. **Losing capacity can be silent.** During Part B, every user-facing signal looked normal while the service ran on half its worker capacity.