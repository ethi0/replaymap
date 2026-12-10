# Calls and latency from traces

replaymap does not receive traces. An OpenTelemetry Collector does, turns them into metrics, and replaymap scrapes the
Collector like any other `/metrics` endpoint:

```
services ── OTLP ──► OpenTelemetry Collector ──► :8889/metrics ◄── replaymap
                     servicegraph connector
```

This keeps services independent of replaymap (they talk to a standard Collector) and keeps replaymap free of a trace
receiver. A working example: [`examples/otel/`](../examples/otel/) — `docker compose up --build`.

## Collector

The **contrib** distribution is required (the `servicegraph` connector is not in the core one). The whole config
is in [`examples/otel/otel-collector.yml`](../examples/otel/otel-collector.yml); the parts that matter to replaymap:

```yaml
connectors:
  servicegraph:
    metrics_flush_interval: 1s          # replaymap reads every frame, metrics must be flushed as often
    latency_histogram_buckets: [1ms, 2ms, 5ms, 10ms, 25ms, 50ms, 100ms, 250ms, 500ms, 1s, 2.5s, 5s, 10s]
    store: { ttl: 2s, max_items: 50000 }
    virtual_node_peer_attributes: [peer.service, db.system.name, db.system, server.address]
exporters:
  prometheus: { endpoint: 0.0.0.0:8889 }
service:
  pipelines:
    traces:  { receivers: [otlp], exporters: [servicegraph] }
    metrics: { receivers: [servicegraph], exporters: [prometheus] }
```

The connector pairs a client span with the server span it caused and counts the pair as one call. It exports:

| Metric | Labels | |
|---|---|---|
| `traces_service_graph_request_total` | `client`, `server` | all calls, failed ones included |
| `traces_service_graph_request_failed_total` | `client`, `server` | failed calls (span status `ERROR`) |
| `traces_service_graph_request_client_seconds` | `client`, `server`, `le` | latency as the caller saw it |
| `traces_service_graph_request_server_seconds` | `client`, `server`, `le` | latency as the callee saw it |

`client` and `server` are `service.name` of the two sides. Checked with collector-contrib 0.128.0.

## replaymap

```yaml
nodes:
  - { id: otelcol, kind: service, optional: true, probe: { http: ["otel-collector:8889/metrics"] } }
calls:
  - { metric: traces_service_graph_request_total, as: total, on: [otelcol], from: $label.client, to: $label.server }
  - { metric: traces_service_graph_request_failed_total, as: fail, on: [otelcol], from: $label.client, to: $label.server }
  - { latency: traces_service_graph_request_client_seconds, on: [otelcol], from: $label.client, to: $label.server }
```

Node ids must equal the `service.name` values, or map them with `alias`. Services known only from traces can be
`kind: external` (no probe, no replica count) or regular nodes with their own probes.

If the services already expose call counters ([integration.md](integration.md), 2a), keep the numbers on the
counters and take only the third rule: counters are exact and immediate, traces add the latency.

## What the services must do

- Send traces over OTLP to the Collector, with `service.name` set.
- Produce a **client** span for every outgoing call and a **server** span for every incoming request, with context
  propagation between services. Standard OpenTelemetry auto-instrumentation does this.
- For calls to things that send no traces (databases, caches, third-party APIs), put the target's name into one of
  the `virtual_node_peer_attributes` on the client span — `peer.service` is the simplest. Without it the call has no
  second end and is not reported.
- Mark failed calls with span status `ERROR`.

## Limits

- **Delay.** A matched pair is reported when both spans have arrived (batching in the SDK adds its own seconds). A
  call to a virtual node is reported only after `store.ttl`. The map built from traces lags a few seconds behind.
- **Sampling.** With head sampling the counts are understated by the sampling ratio; latency stays representative.
  Tail sampling must come after the `servicegraph` connector, otherwise it distorts both.
- **Precision.** Latency is a p95 estimated from histogram buckets over one frame: with few calls per frame it is
  coarse and never finer than a bucket.
- **Several Collector replicas.** The two spans of a pair must reach the same replica (use the load-balancing
  exporter keyed by trace id in front), or pairs are never matched.
- **No chains.** These metrics are edges. "This request went web → api → redis" needs a trace store.
