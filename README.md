# Self-Healing Kubernetes + OpenTelemetry Lab

[![ci](https://github.com/NathanCKC/Self-healing-k8s-plus-OTel/actions/workflows/ci.yaml/badge.svg)](https://github.com/NathanCKC/Self-healing-k8s-plus-OTel/actions/workflows/ci.yaml)

A hands-on lab for learning **Docker, Kubernetes, OpenTelemetry and CI/CD** by building a small system, making it observable, and then breaking it on purpose.

Two Go microservices run on a local Kubernetes cluster, with traces, metrics and logs flowing through an OpenTelemetry Collector into Jaeger, Prometheus and Grafana. On top of that sit autoscaling, load shedding, and a CI/CD pipeline that tests, validates, deploys to a throwaway cluster and publishes images. The final part of the project is a set of **failure experiments**: inject a fault, investigate it with the telemetry, and write it up.

> This is a learning project, not a production template. Every part was built step by step, and the experiment write-ups document what happened, including what went wrong.

## Contents

- [Architecture](#architecture)
- [What's covered](#whats-covered)
- [Tech stack](#tech-stack)
- [Repository layout](#repository-layout)
- [Running it](#running-it)
- [CI/CD pipeline](#cicd-pipeline)
- [Experiments](#experiments)
- [Findings so far](#findings-so-far)
- [Roadmap](#roadmap)

## Architecture

```mermaid
flowchart LR
    client(["client / k6"]) -->|"GET /work"| gateway
    gateway -->|"GET /work"| worker

    subgraph apps ["namespace: default"]
        gateway["gateway<br/>Go, HPA on CPU"]
        worker["worker<br/>Go, KEDA on queue depth"]
    end

    subgraph obs ["namespace: observability"]
        collector["OpenTelemetry Collector"]
        jaeger[("Jaeger")]
        prometheus[("Prometheus")]
        grafana["Grafana"]
    end

    gateway -. "OTLP traces + metrics" .-> collector
    worker -. "OTLP traces + metrics" .-> collector
    collector --> jaeger
    prometheus -->|"scrape :8889"| collector
    prometheus -->|"scrape cAdvisor"| kubelet["kubelet"]
    grafana --> prometheus
    grafana --> jaeger
```

- **gateway** receives requests and calls the worker. It maps worker failures to the right status: `502` (worker failed or unreachable), `503` + `Retry-After` (worker overloaded), `504` (worker too slow).
- **worker** simulates 50–200 ms of work, with a concurrency limit and a bounded queue. When the queue is full, it rejects requests immediately with `503` instead of letting them time out.
- Both services send traces and metrics over OTLP to the Collector, and write JSON logs that include the trace ID, so a log line leads straight to its trace.
- Applications only know the Collector's address. Backends can be swapped or added without touching the Go code.

```
$ curl localhost:8080/work
{"gateway":"ok","worker":{"result":"done","took_ms":143}}
```

## What's covered

| Area | Topics |
|---|---|
| **Go** | `net/http` services, server and client timeouts, context cancellation, graceful shutdown, structured logging with `log/slog`, semaphores and bounded queues, table-driven tests with `httptest`, the race detector |
| **Docker** | Multi-stage builds, distroless non-root images (~15 MB), layer caching, `.dockerignore`, Compose networking |
| **Kubernetes** | Deployments, Services, probes (liveness vs readiness), requests and limits, rolling updates, ConfigMaps, the Downward API, namespaces, RBAC, `kubectl debug` with ephemeral containers |
| **OpenTelemetry** | Tracing with context propagation across services, custom metrics (counters, histograms, up/down counters), resource attributes, the Collector (receivers, processors, exporters) |
| **Metrics & dashboards** | Prometheus, PromQL (`rate`, `histogram_quantile`), RED metrics, cardinality, Grafana provisioning as code, container metrics from cAdvisor |
| **Autoscaling** | metrics-server, HPA, KEDA with a Prometheus trigger, open vs closed load models, Little's Law, load shedding, layer-4 load balancing and keep-alive pinning |
| **CI/CD** | GitHub Actions with a matrix, job dependencies and least-privilege tokens; `gofmt`/`go vet`/tests; manifest validation with kubeconform; a ConfigMap drift check; a smoke test in a kind cluster; publishing images to GHCR |
| **Reliability** | Fault injection (network latency, CPU throttling, ...), investigating from telemetry, written postmortems |

## Tech stack

| Area | Choice |
|---|---|
| Services | Go 1.27, standard library `net/http` |
| Containers | Docker, multi-stage builds, `gcr.io/distroless/static-debian12:nonroot` |
| Local cluster | [kind](https://kind.sigs.k8s.io/) |
| Telemetry | OpenTelemetry Go SDK, OpenTelemetry Collector (contrib) |
| Backends | Jaeger (traces), Prometheus (metrics), Grafana (dashboards) |
| Autoscaling | metrics-server + HPA (gateway), [KEDA](https://keda.sh/) (worker) |
| Load testing | [k6](https://k6.io/) |
| CI/CD | GitHub Actions, kubeconform, GitHub Container Registry |

## Repository layout

```
.
├── services/
│   ├── gateway/                 # Go service: main.go, telemetry.go, tests, Dockerfile
│   └── worker/                  # Go service: main.go, telemetry.go, tests, Dockerfile
├── deploy/
│   ├── observability/           # Config files: Collector, Prometheus, Grafana (used by Compose)
│   ├── k8s/                     # Kubernetes manifests: services, HPA, KEDA ScaledObject
│   │   └── observability/       # Telemetry stack manifests + generated ConfigMaps
│   └── load/                    # k6 load test scripts
├── scripts/
│   └── gen-configmaps.sh        # Builds the ConfigMaps in deploy/k8s/observability from deploy/observability
├── docs/
│   └── experiments/             # Failure experiment write-ups
├── .github/workflows/ci.yaml    # CI/CD pipeline
└── compose.yaml                 # The whole stack in Docker Compose
```

The files in `deploy/observability/` are the source configs. The ConfigMaps in `deploy/k8s/observability/` are generated from them: after editing a config, run `./scripts/gen-configmaps.sh`. CI fails if the two are out of sync.

## Running it

### Option 1: Docker Compose (quickest)

Requires Docker.

```bash
docker compose up --build
curl localhost:8080/work
```

| UI | URL |
|---|---|
| Grafana | http://localhost:3000 |
| Jaeger | http://localhost:16686 |
| Prometheus | http://localhost:9090 |

### Option 2: Kubernetes with kind

Requires Docker, [kind](https://kind.sigs.k8s.io/) and `kubectl`.

**1. Create the cluster and load the images**

```bash
kind create cluster --name lab

docker build -t gateway:dev services/gateway
docker build -t worker:dev services/worker
kind load docker-image gateway:dev worker:dev --name lab
```

**2. Deploy the observability stack**

```bash
kubectl apply -f deploy/k8s/observability/namespace.yaml
kubectl apply -f deploy/k8s/observability/
kubectl -n observability get pods
```

**3. Install the autoscaling components**

```bash
# metrics-server (kind's kubelet uses a self-signed certificate)
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
kubectl -n kube-system patch deployment metrics-server --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
```

Then install KEDA by following the [KEDA deployment guide](https://keda.sh/docs/latest/deploy/).

**4. Deploy the services**

```bash
kubectl apply -f deploy/k8s/
kubectl rollout status deployment/gateway
kubectl rollout status deployment/worker
```

**5. Try it**

```bash
kubectl port-forward svc/gateway 8080:8080 &
curl localhost:8080/work

kubectl -n observability port-forward svc/grafana 3000:3000 &
kubectl -n observability port-forward svc/jaeger 16686:16686 &
kubectl -n observability port-forward svc/prometheus 9090:9090 &
```

**Generate load** (k6 runs inside the cluster):

```bash
# Steady closed-model load: 10 virtual users for 5 minutes
kubectl run k6 --rm -i --restart=Never --image=grafana/k6 -- \
  run -e VUS=10 -e DURATION=5m - < deploy/load/k6-steady.js

# Open-model load at a fixed arrival rate, to trigger autoscaling and load shedding
kubectl run k6 --rm -i --restart=Never --image=grafana/k6 -- run - < deploy/load/k6-open.js
```

### Run the tests

```bash
cd services/gateway && go test -race -cover ./...
cd services/worker  && go test -race -cover ./...
```

## CI/CD pipeline

Every push and pull request runs [`ci.yaml`](.github/workflows/ci.yaml):

```mermaid
flowchart LR
    go["go (gateway, worker)<br/>gofmt · vet · test -race"] --> smoke
    manifests["manifests<br/>kubeconform -strict"] --> smoke
    smoke["smoke<br/>kind cluster · deploy · curl /work"] --> publish
    configmaps["configmaps<br/>drift check"] --> publish
    publish["publish (gateway, worker)<br/>push to GHCR · main only"]
```

| Job | What it catches |
|---|---|
| `go` | Unformatted code, suspicious constructs, failing tests and data races |
| `manifests` | Invalid manifests: unknown fields, wrong types, missing required fields (including the KEDA CRD) |
| `configmaps` | Config files changed without regenerating their ConfigMaps |
| `smoke` | Problems that are only visible at runtime: the app is deployed into a fresh kind cluster and must answer a real request |
| `publish` | Runs only on `main`, after everything else passed. Pushes `ghcr.io/nathanckc/<service>:sha-<commit>` and `:main` |

Pull requests run every check but never publish. The workflow token is read-only by default; only the `publish` job can write packages.

## Experiments

Each experiment injects one fault, investigates it from the telemetry alone, and is written up with predictions, a timeline, the root cause, and what would have detected it sooner.

| # | Experiment | Fault | Status |
|---|---|---|---|
| 01 | [Network latency on one worker pod](docs/experiments/01-network-latency.md) | `tc netem` delay inside one pod's network namespace | Done |
| 02 | [CPU throttling on the gateway](docs/experiments/02-cpu-throttling.md) | CPU limit lowered from 200m to 20m | Done |
| 03 | [Memory leak in workers](docs/experiments/03-memory-leak.md) | A leak in the worker until it is OOMKilled | Done |
| 04 | Failing probe | A misconfigured readiness/liveness probe | Planned |

## Findings so far

A few results that surprised me during the project:

- **Keep-alive connections defeat Kubernetes load balancing.** A Service balances connections, not requests. New pods added by the HPA sat idle because the clients' existing connections stayed on the old pods. In Experiment 01, a recovered pod received no traffic at all for the same reason.
- **Scaling on the right signal helps, but can't beat the delay.** Under a load above capacity, CPU-based scaling failed 6.77% of requests and KEDA scaling on queue depth failed 5.47%. Both lost to the ~30–50 s it takes for a metric to reach the autoscaler and a new pod to start.
- **Load shedding protects the seconds; autoscaling fixes the minutes.** Adding a bounded queue that rejects excess requests immediately turned slow `504` timeouts into fast `503`s with `Retry-After` (0 timeouts), cut p95 latency from 2.01 s to 441 ms, and needed far fewer concurrent clients.
- **Server-side metrics can't see the network.** With a 300 ms delay on one pod, the worker's metrics stayed flat; only the trace showed where the time went (Experiment 01).
- **Throttling happens below the CPU limit.** At 65% of its limit, the gateway was still throttled in 10–12% of CPU periods. Once CPU-bound, its throughput followed CPU budget ÷ CPU cost per request (Experiment 02).
- **The tests found a real bug.** Writing unit tests for the load-shedding code exposed a case where a queue size of 0 rejected every request.

## Roadmap

- [x] Phase 1: Go services (gateway and worker)
- [x] Phase 2: Multi-stage Docker images and Compose
- [x] Phase 3: Kubernetes on kind: probes, limits, self-healing
- [x] Phase 4: Observability: traces, metrics, logs, Collector, Grafana
- [x] Phase 5: Autoscaling: HPA, KEDA, load shedding
- [x] Phase 6: Unit tests and CI/CD
- [ ] Phase 7: Failure experiments (3 of 4 done)