# Changelog

## 0.1.1 — 2026-12-10

- `-version` flag; the version is printed at startup.
- Release workflow: a `v*` tag builds and publishes the image for linux/amd64 and linux/arm64.

## 0.1.0 — 2026-12-10

First public release.

- Live map of calls between services and stores, one frame per second.
- Calls from Prometheus counters, latency from histograms, including metrics an OpenTelemetry Collector derives
  from traces.
- Replica counts, gauges and roles on nodes; reachability checks for external nodes.
- Seven days of history on disk with replay.
- Image `ethi0/replaymap` for linux/amd64 and linux/arm64.
