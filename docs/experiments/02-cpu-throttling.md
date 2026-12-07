# Experiment 02: CPU throttling on the gateway

## Summary

The gateway's CPU limit was lowered step by step from 200m to 20m under a steady load. At 100m, the gateway averaged only 65% of its limit, yet 10–12% of its CPU periods were throttled, with no visible change in latency. At 50m and 20m, the gateway needed more CPU than its limit allowed: usage sat at the limit, 86–100% of periods were throttled, throughput fell from ~78 to ~23 req/s, and gateway p99 rose from 248 ms to 898 ms. The worker was unaffected throughout.

Once the gateway was CPU-bound, its throughput followed one rule: **request rate ≈ total CPU limit ÷ CPU cost per request** (about 1.7 ms of CPU per request).

## Setup

| Item | Value |
|---|---|
| Cluster | kind, single node (`lab`) |
| Gateway | 2 pods, CPU request 50m; its HPA was removed for the experiment so the replica count stayed fixed |
| Worker | 2 pods (KEDA minimum); 50–200 ms of work per request |
| Load | k6 in the cluster, closed model, 10 VUs, no think time, 4 minutes per stage |
| Container metrics | Prometheus scraping the kubelet's cAdvisor endpoint (`/metrics/cadvisor`) |
| Host | 8 CPUs (`nproc`) |

> **Caveat: all stages ran with `GODEBUG=containermaxprocs=0`.** The variable was left over from an earlier attempt (see [First attempt](#first-attempt)): `kubectl apply` did not remove it because it had been added with `kubectl set env`. As a result, Go ignored the container's CPU limit and ran with **GOMAXPROCS = 8** (the host's CPU count) instead of the Go 1.25+ default of 2. The results below therefore show how a Go service built **before Go 1.25** behaves under a CPU limit.

### How each stage was run

Every limit change creates new pods (a rollout). k6 was restarted after each rollout had finished, so that its connections spread across the new pods:

```bash
stage() {  # usage: stage <cpu request> <cpu limit>
  kubectl set resources deployment gateway -c "$C" --requests=cpu="$1" --limits=cpu="$2"
  kubectl rollout status deployment/gateway
  kubectl delete pod k6 --ignore-not-found --wait
  kubectl run k6 --rm -i --restart=Never --image=grafana/k6 -- \
    run -e VUS=10 -e DURATION=4m - < deploy/load/k6-steady.js
}

stage 50m 200m   # baseline
stage 50m 100m
stage 50m 50m
stage 20m 20m    # a limit can't be lower than the request
stage 50m 50m    # 50m again, with balanced load
```

The first minute of each stage was treated as warm-up; values were recorded over the last three minutes.

### Queries

```promql
# CPU used per pod (cores)
sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="default", container="gateway"}[1m]))

# CPU limit (cores)
max(container_spec_cpu_quota{namespace="default", container="gateway"}
  / container_spec_cpu_period{namespace="default", container="gateway"})

# Throttle ratio: share of CPU periods in which the container ran out of quota
sum by (pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="default", container="gateway"}[1m]))
  /
sum by (pod) (rate(container_cpu_cfs_periods_total{namespace="default", container="gateway"}[1m]))
```

## Background: how a CPU limit is enforced

A CPU limit is not "a fraction of a core". The kernel's CFS scheduler gives the container a **quota of CPU time per 100 ms period**, shared by all of its threads:

| Limit | Quota per 100 ms period |
|---|---|
| 200m | 20 ms |
| 100m | 10 ms |
| 50m | 5 ms |
| 20m | 2 ms |

When the quota is used up, **every thread in the container is paused until the next period begins**. That period is counted as *throttled*. A request being processed at that moment freezes for the rest of the period.

The more threads run in parallel, the faster the quota runs out. With GOMAXPROCS = 8, eight threads can use a 5 ms quota in well under a millisecond of real time, then wait for the rest of the period. Because of this, a container can be throttled even when its **average** usage is below its limit: the average hides the bursts inside each 100 ms period.

## Predictions

Written before the first limit change.

1. At 50m, the gateway's average CPU usage might not reach the limit, but throttling could still appear.
2. p95 and p99 will rise more than p50, because the container freezes after short bursts of work.
3. The request rate will fall (closed model).
4. In a trace, gaps will appear before or after the worker span.
5. The worker won't notice anything.
6. The gateway's readiness probe (1 s timeout) will keep passing.

## Results

### Timeline (local time)

| Time | Stage |
|---|---|
| 14:53:31 | Stage 1: baseline, limit 200m |
| 14:59:16 | Stage 2: limit 100m |
| 15:05:17 | Stage 3: limit 50m (load unbalanced between the pods; not used for comparison) |
| 15:11:35 | Stage 4: limit 20m (request also lowered to 20m) |
| 15:17:21 | Stage 5: limit 50m again, load balanced |
| 15:22:19 | Stage 5 repeated without any configuration change (see [Measurement noise](#measurement-noise)) |

![Gateway and worker latency and request rate across all stages](images/02-latency-and-rate.png)

![Gateway CPU used vs limit, and throttle ratio, across all stages](images/02-cpu-and-throttling.png)

### Gateway, per stage

| Limit | CPU used per pod | Throttle ratio per pod | Request rate | p50 | p95 | p99 |
|---|---|---|---|---|---|---|
| 200m | 84m / 55m | ~0% / ~0% | 70–87 req/s | 139 ms | 239 ms | 248 ms |
| 100m | 65m / 65m | 10.0% / 12.2% | 68–85 req/s | 141 ms | 239 ms | 248 ms |
| 50m | 47m / 47m | 86.4% / 92.7% | 50–62 req/s | 165 ms | 391 ms | 486 ms |
| 20m | 19m / 19m | 100% / 100% | 22–24 req/s | 259 ms | 655 ms | 898 ms |

The 50m row is from stage 5, where both pods carried a similar load.

**The worker did not change in any stage:** p50 137–139 ms, p95 239 ms, p99 248 ms.

### Two kinds of throttling

- **Below the limit (100m):** average usage was 65m, only 65% of the limit, but 10–12% of periods were throttled. Short bursts of work used up the 10 ms quota before the period ended. Latency did not visibly change, but see the [measurement caveat](#a-limit-of-the-latency-histograms) below.
- **Saturation (50m and 20m):** the gateway needed more CPU than its limit, so usage sat **at** the limit and nearly every period was throttled. Requests queued for CPU time, which raised every percentile and cut throughput.

### Throughput follows the CPU budget

Dividing the gateway's total CPU usage by its request rate gives the CPU cost of one request:

| Limit | Gateway CPU (both pods) | Request rate | CPU per request |
|---|---|---|---|
| 200m | 139m | ~78 req/s | 1.8 ms |
| 100m | 130m | ~76 req/s | 1.7 ms |
| 50m | 94m | ~56 req/s | 1.7 ms |
| 20m | 38m | ~23 req/s | 1.7 ms |

The cost stays at about 1.7 ms per request. Once the gateway is CPU-bound, its maximum throughput can therefore be calculated in advance: at 20m, 2 pods × 20 ms per second ÷ 1.7 ms ≈ 23.5 req/s, against 22–24 req/s measured.

The latency follows from the closed model (Little's Law): 10 VUs ÷ 23 req/s ≈ 435 ms average per request at 20m, against about 125 ms at the baseline.

### The effect of an unbalanced load

Stage 3 and stage 5 used exactly the same configuration (the same ReplicaSet). In stage 3, however, k6's 10 connections were split unevenly: one pod used 46m of CPU and was throttled 100% of the time, while the other used 27m and was throttled 7% of the time.

| 50m limit | Stage 3 (unbalanced) | Stage 5 (balanced) |
|---|---|---|
| Request rate | 47–50 req/s | 50–62 req/s |
| p95 / p99 | 452 / 546 ms | 391 / 486 ms |

The overloaded pod became the bottleneck. With only 10 long-lived connections assigned at random, an uneven split like 7/3 is common, even when k6 is restarted after the rollout.

### Measurement noise

Stage 5 was repeated at 15:22 with no effective configuration change (an intended `GODEBUG` change was already in place, so no new pods were created). The two runs give the noise level of this setup:

| 50m limit | 15:17 run | 15:22 run |
|---|---|---|
| p50 / p95 / p99 | 165 / 391 / 486 ms | 162 / 386 / 482 ms |
| Request rate | 50–62 req/s | 48–60 req/s |
| Throttle ratio | 86.4% / 92.7% | 92.1% / 75.7% |

Latency percentiles differ by about 5 ms between identical runs. Differences of that size should not be treated as an effect. The throttle ratio varies much more, which reflects how the load happened to be split.

### A limit of the latency histograms

At the baseline, the gateway and the worker report exactly the same p95 (239 ms) and p99 (248 ms). Identical values on two different services indicate that the percentiles are being **interpolated inside a single histogram bucket**: the default HTTP histogram buckets jump from 100 ms to 250 ms. A change of a few milliseconds inside that range cannot be measured, so the 100m stage's throttling may have added latency that the dashboard simply could not resolve. Traces, or finer HTTP histogram buckets, would be needed to tell.

## Investigation

How this fault looks from the outside, without knowing the cause:

1. **Gateway latency rises while worker latency stays flat**, as in [Experiment 01](01-network-latency.md). On its own, this points to something between the client and the worker.
2. **The difference from a network fault:** gateway CPU usage sits at its limit, the throttle ratio is high, and **every gateway pod** is affected, not just one. In Experiment 01, one pod was slow and the gateway's CPU was normal.
3. **The request rate tracks the CPU budget.** Halving the limit roughly halved the throughput once the gateway was saturated.

![A trace from the 20m stage](images/02-trace-20m.png)

## Root cause

The gateway's CPU limit was below what it needed for this load. At 10 VUs, each gateway pod used about 55–85m of CPU (around 1.7 ms per request). With a 50m or 20m limit, the pods ran out of quota in almost every 100 ms period and requests waited for CPU time. At 100m, the limit was above the average demand, but short bursts still used up the quota in 10–12% of periods.

## Fix and verification

The original manifest was re-applied (limit 200m), and the gateway HPA was restored:

```bash
kubectl set env deployment/gateway GODEBUG-     # must be removed explicitly; apply won't remove it
kubectl apply -f deploy/k8s/gateway.yaml
kubectl apply -f deploy/k8s/gateway-hpa.yaml
kubectl set env deployment/gateway --list       # check, GODEBUG must not be listed
```


## Predictions vs reality

| # | Prediction | Result |
|---|---|---|
| 1 | Average usage below the limit at 50m, but throttled | Partly. This happened at 100m (65% of the limit, 10–12% throttled). At 50m, the gateway needed more than the limit, so usage sat at the limit |
| 2 | p95 and p99 rise more than p50 | True. At 20m, p50 rose by 120 ms and p99 by 650 ms. The main cause was queueing for CPU time, not just freezes after bursts |
| 3 | The request rate falls | True. From ~78 to ~23 req/s, in proportion to the CPU budget |
| 4 | Gaps appear around the worker span | True. Gaps can appear before and after the worker span, also between gateway HTTP GET and gateway GET/ work |
| 5 | The worker doesn't notice | True. Its latency stayed flat in every stage |
| 6 | Readiness keeps passing | True. No pods were restarted |

## What would have caught it sooner

- **Throttle ratio:** an alert when a container is throttled in more than about 25% of periods for 5 minutes. Without this panel, the symptoms look like a network problem (gateway slow, worker fine).
- **CPU usage as a share of the limit:** an alert above about 80%. This would have flagged the 50m and 20m stages before latency rose much.
- **Finer HTTP histogram buckets** (for example 150 ms and 200 ms between 100 ms and 250 ms), so that small latency changes become measurable.
- **Capacity from CPU cost:** with a cost of ~1.7 ms per request, the maximum throughput for any limit can be calculated, and a too-low limit can be spotted before deploying it.

## Lessons

1. **A CPU limit is a quota per 100 ms period.** When it runs out, every thread in the container stops until the next period.
2. **Throttling can happen below the limit.** At 100m, the average usage was 65% of the limit and 10–12% of periods were still throttled. Averages hide bursts.
3. **Two signatures:** usage below the limit with some throttling (bursts), or usage at the limit with nearly constant throttling (saturation).
4. **A CPU-bound service's throughput can be calculated:** CPU budget ÷ CPU cost per request.
5. **Compare stages only under the same load split.** The same configuration gave noticeably different results when the load was unbalanced.
6. **Measure the noise first.** Two identical runs differed by about 5 ms; smaller differences are not results.
7. **Know the resolution of your metrics.** With 100–250 ms histogram buckets, a few milliseconds of extra latency are invisible.
8. **`kubectl apply` doesn't remove what it didn't add.** A variable added with `kubectl set env` survived every `apply`, and silently changed this whole experiment. The live state of a cluster can drift from the repository in ways `apply` and `kubectl diff` cannot show.

## First attempt

An earlier run (14:03–14:25) was discarded, but it produced three findings:

- **A rollout pins the load onto the first Ready pod.** When the old gateway pods terminated, k6 reconnected immediately, and most of its connections went to whichever new pod was Ready first. In every stage, one pod was throttled 100% while the other was nearly idle. Restarting k6 after each rollout fixed this in the second run.
- **Four pod names in one ReplicaSet did not mean four pods.** The Grafana legend listed four pods for the 50m ReplicaSet, which suggested that something had scaled the gateway to 4. The Deployment and ReplicaSet events showed instead that the ReplicaSet had been scaled up **twice**, two pods each time, because returning to 50m produced the same pod template and therefore reused the same ReplicaSet. An initial theory that the HPA was responsible was ruled out by the same events.
- **`GODEBUG` survived the restore.** It had been added with `kubectl set env` for a GOMAXPROCS comparison and was not removed by `kubectl apply`. It stayed in place for the whole second run (see the caveat in [Setup](#setup)).