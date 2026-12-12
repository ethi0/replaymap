# Preparing an infrastructure for replaymap

replaymap can read everything from a Prometheus server you already run — then it needs access to its API only, see
"Prometheus as the source" in [configuration.md](configuration.md) and skip section 1 below. Otherwise it learns
everything from two kinds of checks it performs itself, once per frame:

1. **Is the node alive?** An HTTP GET of a metrics endpoint, or a TCP connect to a port.
2. **Who called whom?** The increase of counters (and histograms) found in the bodies of those metrics endpoints.

So an infrastructure is ready for replaymap when (a) replaymap can reach the nodes over the network and (b) something
exposes counters from which calls can be derived. This page describes both.

## 1. Network and access

| Requirement | Why |
|---|---|
| replaymap can open TCP connections to every probed address | liveness of stores (`probe.tcp`) and scraping (`probe.http`) |
| Metrics endpoints answer plain HTTP, or HTTPS with a bearer token, basic auth or a client certificate | see `auth` in [configuration.md](configuration.md) |
| A DNS name of a service resolves to **all** of its instances | every IP is counted as one replica (`2/3` in the node) |
| A scrape answers within one frame (1 s by default) | a slower answer is a missed frame; `down_after` missed frames mean "down", and the log says the answer did not fit |
| A persistent volume | history: 7 MB for five days of a 41-node system with light traffic; 1–2 GB is a wide margin |
| replaymap itself is reachable by browsers only through something that authenticates | replaymap has no login |
| The expected number of replicas is known in advance | it is written in the config (`replicas`); replaymap does not ask an orchestrator |

Replica discovery is DNS only. A docker compose service name resolves to the IPs of all its containers. In
Kubernetes use a **headless** Service (`clusterIP: None`): it resolves to pod IPs; a regular ClusterIP Service
resolves to one virtual IP and the node will always show `1/1`. In a dual-stack cluster the name gives two
addresses per pod; replaymap uses the IPv4 ones. A list of addresses in one probe adds up, which
suits fixed hosts: `tcp: ["db-1:5432", "db-2:5432"]` with `replicas: 2`.

For a store, the TCP probe says only "the port accepts connections". It does not log in and needs no account.
What only the store knows — replication lag, queries a pooler passed on — comes from its exporter
(`postgres_exporter`, `redis_exporter`, `pgbouncer_exporter`): list it under `probe.scrape` of the node and use
its series in `calls` and `gauges` ([configuration.md](configuration.md)). The account lives in the exporter.

## 2. Where calls come from

There are several ways; they can be mixed in one config.

### 2a. Counters in the services (most precise)

Every service exposes two counters in the Prometheus text format on its `/metrics`:

```
# incoming requests, counted by the service itself
http_requests_total{route="/cart/{id}",status="200"} 1041
# outgoing calls: one counter for all dependencies, the target in a label
dep_calls_total{dep="postgres",result="ok"} 5210
dep_calls_total{dep="redis",result="error"} 3
```

Metric and label names are free — they are named in the rules. What matters is the meaning:

- **One increment per call**, made in the client wrapper (database driver hook, HTTP transport, Redis hook), not at
  call sites: then no call is forgotten.
- **`dep` is where the call went**: a node id from `replaymap.yml` or a value mapped to one by `alias`. Low cardinality:
  never a URL or a query.
- **A failure means "could not reach it or it could not answer"**: network error, timeout, HTTP 5xx, connection pool
  exhausted. An SQL error, "no rows", a cache miss, HTTP 4xx are completed calls — count them as `ok`. Otherwise the
  map turns red on user mistakes.
- Routes in the incoming counter are templates (`/cart/{id}`), not raw paths.

Rules for these two counters:

```yaml
calls:
  - metric: http_requests_total
    from: clients                       # a node of kind: external
    skip: { route: "/healthz|/metrics" }
    fail: { status: "5.." }
  - metric: dep_calls_total
    to: $label.dep
    fail: { result: error }
```

This gives exact numbers every second and needs nothing but the services themselves.

### 2b. Metrics that already carry both ends

If something already exports a counter with the caller and the callee in labels, no change to the services is
needed: point a node's http probe at that endpoint and take both ends from labels.

```yaml
nodes:
  - { id: gateway, kind: service, probe: { http: ["gateway:9901/metrics"] } }
calls:
  - { metric: proxy_requests_total, on: [gateway], from: $label.source, to: $label.destination, fail: { code: "5.." } }
```

Metrics that exist only inside a Prometheus server (service mesh sidecar metrics, for example) are read through
its API: add the `prometheus` section and write the same rule without `on:`.

### 2c. Traces through an OpenTelemetry Collector

Services that send OpenTelemetry traces need no extra counters: a Collector turns traces into "client → server"
metrics with latency histograms, and replaymap scrapes the Collector. See [opentelemetry.md](opentelemetry.md).

Trade-offs against 2a: calls to things that send no traces (databases, external APIs) appear with a delay of a few
seconds; with sampling the call counts are understated. A good combination is counters for the numbers and traces
for latency — a rule may have only `latency:`.

### 2d. No topology at all

With `discover` in the config the ends of calls become nodes by themselves; together with a Prometheus source a
map needs nothing but a few rules. See "Discovered nodes" in [configuration.md](configuration.md).

### Which one

| | Change to the services | Precision | Delay |
|---|---|---|---|
| 2a. Counters, scraped directly | a counter in the client wrapper | exact, per frame | none |
| 2b. Metrics with both ends | none | as exact as the exporter | none |
| 2c. Traces through a Collector | none, if they already send traces | understated under sampling; has latency | seconds |
| The same series through Prometheus | none | the average of a scrape interval | one scrape interval |

## 3. Checklist

- [ ] either replaymap reads from Prometheus (`prometheus` section), or:
- [ ] every service has a metrics endpoint reachable from replaymap; credentials, if needed, are in an `auth` profile
- [ ] service names resolve to all instances (headless Services in Kubernetes)
- [ ] calls are available by one of 2a / 2b / 2c
- [ ] label values that name a target match node ids, or are listed in `alias`
- [ ] `replaymap -config replaymap.yml -check` passes
- [ ] replaymap has a persistent volume for `/data`
- [ ] the replaymap UI is published only behind authentication
- [ ] replaymap itself is watched: its `/metrics` is scraped and the alerts are loaded ([monitoring.md](monitoring.md))
