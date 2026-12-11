# replaymap — a live map of calls between services

replaymap draws the services and stores of a system as a graph and shows, frame by frame (one frame per second), who
called whom, what failed, how long the calls took and how many replicas of every node are alive. History is kept
for seven days and can be replayed.

![A real 40-node system: the live map, then a replay at 20× of a Redis outage — the node turns red, calls to it fail, it comes back](docs/demo.gif)

One static Go binary with the UI embedded, one YAML file with the topology, history in plain files on disk. No
database, no dependency on Prometheus or Grafana: replaymap reads `/metrics` endpoints itself.

```
/metrics of services ─┐
/metrics of an OTel   ├─► replaymap: one poll per frame ─► frame ─┬─► history files (one per hour, gzip, 7 days)
  Collector (traces)  │   • live replicas of a node               └─► SSE ─► browser (SVG)
TCP ports of stores ──┘   • counter increase = calls
                          • histogram increase = latency
```

## Try it

Made-up traffic, no services needed:

```bash
go run . -config replaymap.example.yml -demo      # http://localhost:9120
```

The same from the published image:

```bash
docker run --rm -p 9120:9120 -v "$PWD/replaymap.example.yml:/replaymap.yml:ro" \
  ethi0/replaymap -config /replaymap.yml -demo
```

In Kubernetes, with the [Helm chart](charts/replaymap):

```bash
helm install replaymap oci://ghcr.io/ethi0/charts/replaymap --set demo=true
kubectl port-forward svc/replaymap 9120:9120      # http://localhost:9120
```

No topology to write, from a Prometheus you already have — the ends of calls become nodes
([examples/prometheus/discover.yml](examples/prometheus/discover.yml)):

```yaml
prometheus: { url: "http://prometheus.monitoring.svc:9090", every: 30s }
discover: { targets: job }
calls:
  - { metric: dep_calls_total, from: $label.job, to: $label.dep, fail: { result: error } }
```

A map built from traces (replaymap + OpenTelemetry Collector + a trace generator):

```bash
cd examples/otel && docker compose up --build  # http://localhost:9120
```

## Documentation

| | |
|---|---|
| [docs/integration.md](docs/integration.md) | **start here**: what your infrastructure has to provide for replaymap to see it |
| [docs/configuration.md](docs/configuration.md) | `replaymap.yml` reference: nodes, probes, rules, Prometheus as the source, authentication; flags and environment variables |
| [docs/opentelemetry.md](docs/opentelemetry.md) | calls and latency from traces through an OpenTelemetry Collector |
| [docs/kubernetes.md](docs/kubernetes.md) | running in Kubernetes: the Helm chart, what to prepare in the cluster |
| [docs/monitoring.md](docs/monitoring.md) | watching replaymap itself: its own metrics, readiness, ready-made alerts |
| [docs/api.md](docs/api.md) | HTTP API and the frame format; embedding into Grafana |

## Reading the graph

| What you see | What it means |
|---|---|
| Green line | a call to a service in the current frame |
| Blue line | a call to a store |
| Amber line | the call was slower than the `slow` threshold |
| Line turns grey | no calls; the colour fades over `fade` frames (8), the link itself stays |
| Red dashed line | the last frame with calls had only failures. Stays until a successful call passes over the same link |
| Red dotted line | the called node is down and no calls are measured on this link — typical when only the called side counts them. Without it such a link would just turn grey during the outage |
| Sparse dashes | the dependency is declared in `needs`, no call has been seen yet |
| Thickness and number | calls per frame; `12 3✕` is twelve calls, three of them failed |
| Dot in a node, `2/3` | replicas answering out of the expected: green — all, yellow — some, red — none |
| Dashed frame | an external node, or an optional node that has never answered. An external node with `probe.url` / `probe.tcp` is coloured by reachability like any other |
| Cut corners / rounded / pill | worker / service / store |
| Coloured bar under the name | group (domain). The group buttons above the graph highlight a group |
| `#tag` buttons | tags (`tags` in the config): labels across groups — core, data, cache, external APIs. A click focuses the map on a tag |

Clicking a node dims everything but its links and lists its incoming and outgoing calls on the right, with their
age and latency (p95). Clicking a link puts that one link in focus — it and its two ends stay, the rest dims, and
its last calls are shown on the right; a second click on it (or a click on empty space, or `Esc`) clears the focus.
A node with a role (`roles` in the config: primary / standby, read from a metric) prints it next to the name. A link without calls for longer than `REPLAYMAP_FORGET` (a day) disappears from the graph.

A paused map can be sent as a link: the address bar follows the frame, the window and the selection.

A hole in the history — replaymap was not running — is a dashed amber line on the activity strip and an event in
the log ("no frames for 5 min before this one"); frames around it are not silently glued together.

Below the graph: the activity strip (bar height — number of calls, red part — failures, red line at the bottom —
some node is down) and the scrubber. Keys: space — pause, ←/→ — one frame.

History: "window" is the last 15 minutes … 7 days, "until" is the end of the window (empty = now). In long windows
frames are merged: calls are summed, a node gets its worst state and a link its worst latency within the interval,
so a short outage is not lost. "Detail ±5 min" opens ten minutes around the current frame second by second.

## What replaymap does not do

- **No authentication, no TLS.** Like Prometheus, it is meant for an internal network; put it behind a reverse proxy
  with authentication to expose it.
- **No per-request chains.** replaymap shows edges ("api called redis 14 times, p95 1.2 ms"), not "this request caused
  that one". That needs a trace store (Tempo, Jaeger).
- **One instance.** History lives on its disk.

## Code

| File | |
|---|---|
| `config.go` | parsing and validation of `replaymap.yml` |
| `collect.go`, `promtext.go` | probing, reading counters and histograms, `calls` rules |
| `store.go` | history: segments, key frames, merging, compression, retention |
| `main.go` | frame loop, SSE, HTTP |
| `demo.go` | made-up traffic |
| `web/` | UI (SVG, no build step, no external libraries); strings in `web/i18n.js` (English, Russian) |

```bash
gofmt -l . && go vet ./... && go test ./...
```

## License

[Apache License 2.0](LICENSE).
