# replaymap — a live map of calls between services

replaymap draws the services and stores of a system as a graph and shows, frame by frame (one frame per second), who
called whom, what failed, how long the calls took and how many replicas of every node are alive. History is kept
for seven days and can be replayed.

![A real 40-node system: the live map, then a replay at 20× of a Redis outage — the node turns red, calls to it fail, it comes back](docs/demo.gif)

One static Go binary with the UI embedded, one YAML file with the topology, history in plain files on disk. No
database and no agents: replaymap reads the `/metrics` endpoints of the services itself — or asks a Prometheus you
already run.

```
/metrics of services ─┐
/metrics of an OTel   │
  Collector (traces)  ├─► replaymap: one poll per frame ─► frame ─┬─► history files (one per hour, gzip, 7 days)
TCP ports of stores ──┤   • live replicas of a node               └─► SSE ─► browser (SVG)
or the query API of   │   • counter increase = calls
  your Prometheus ────┘   • histogram increase = latency
```

## Try it

Made-up traffic, no services needed:

```bash
go run . -config replaymap.example.yml -demo      # http://localhost:9120
```

The same from the published image (linux/amd64 and linux/arm64), or as a binary:

```bash
docker run --rm -p 9120:9120 -v "$PWD/replaymap.example.yml:/replaymap.yml:ro" \
  ethi0/replaymap -config /replaymap.yml -demo

go install github.com/ethi0/replaymap@latest && replaymap -config replaymap.example.yml -demo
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
| [charts/replaymap](charts/replaymap/README.md) | values of the Helm chart |
| [CHANGELOG.md](CHANGELOG.md) | what changed in every release |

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
| Thickness and number | calls per frame; `12 3✕` is twelve calls, three of them failed. The number is printed from two calls up; with more than 30 links active at once it stays only on the selected ones |
| Time on a line, `1.2 ms` | latency (p95 of the frame): printed on a slow link and on the links of the selected node |
| Dot in a node, `2/3` | replicas answering out of the expected: green — all, amber — some, red — none. More than expected (`5/3`) is not an error |
| Value under the replica count | a gauge (`gauges` in the config): replication lag, queue length. The node turns amber when it reaches `warn` |
| Dashed frame | an external node, a node found by `discover`, or an optional node that has never answered. An external node with `probe.url` / `probe.tcp` is coloured by reachability like any other |
| Cut corners / rounded / pill | worker / service / store |
| Coloured bar under the name | group (domain). The group buttons above the graph highlight a group |
| `#tag` buttons | tags (`tags` in the config): labels across groups — core, data, cache, external APIs. A click focuses the map on a tag |

Clicking a node dims everything but its links and lists its incoming and outgoing calls on the right, with their
age and latency (p95). Clicking a link puts that one link in focus — it and its two ends stay, the rest dims, and
its last calls are shown on the right; a second click on it (or a click on empty space, or `Esc`) clears the focus.
A node with a role (`roles` in the config: primary / standby, read from a metric) prints it next to the name. A
link without calls for longer than `-forget` (a day) disappears from the graph.

On the right: the nodes, what is down first, and the events of the last frames — failures, first calls, nodes
going down and coming back, a change of role, a gauge crossing its threshold.

Below the graph: the activity strip (bar height — number of calls, red part — failures, red line at the bottom —
some node is down) and the scrubber; a click on the strip jumps to that frame. Keys: space — pause and play,
←/→ — one frame, `Esc` — clear the selection. Playback runs at 1×, 2×, 5× or 20×.

History: "window" is the last 15 minutes … 7 days, "until" is the end of the window (empty = now). In long windows
frames are merged — a frame is 5 s in the 1 h window, 30 s in 6 h, 2 min in 24 h, 15 min in 7 days: calls are
summed, a node gets its worst state and a link its worst latency within the interval, so a short outage is not
lost. "Detail ±5 min" opens ten minutes around the current frame without merging.

A hole in the history — replaymap was not running — is a dashed amber line on the activity strip and an event in
the log ("no frames for 5 min before this one"); frames around it are not silently glued together.

A paused map can be sent as a link: the address bar follows the frame, the window and the selection.

The header shows the mode — live, paused or history — and, in the corner, the version of replaymap and of the
Helm chart it was installed with.

## What replaymap does not do

- **No login and no TLS of its own.** Like Prometheus, it is meant for an internal network; put it behind a reverse
  proxy with authentication to expose it. (What it reads may well be protected: tokens, basic auth and client
  certificates for fetching metrics are the `auth` section of the config.)
- **No per-request chains.** replaymap shows edges ("api called redis 14 times, p95 1.2 ms"), not "this request caused
  that one". That needs a trace store (Tempo, Jaeger).
- **One instance.** History lives on its disk; a second instance would keep a history of its own.
- **No Kubernetes API.** Replicas are the addresses a DNS name resolves to (or the targets Prometheus has), and the
  expected number is written in the config: it does not follow an autoscaler.
- **No alerts about your system.** Those belong on the metrics the map is drawn from. replaymap exports its own
  health and whether a node is up ([docs/monitoring.md](docs/monitoring.md)).

## Code

| File | |
|---|---|
| `config.go` | parsing and validation of `replaymap.yml` |
| `collect.go`, `promtext.go` | probing, reading counters and histograms, `calls` rules |
| `auth.go` | credentials and TLS for fetching metrics |
| `prom.go` | a Prometheus server as the source |
| `discover.go` | nodes found from the ends of calls |
| `store.go` | history: segments, key frames, merging, compression, retention |
| `metrics.go` | replaymap's own `/metrics` and `/readyz` |
| `main.go` | frame loop, config reload, SSE, HTTP |
| `demo.go` | made-up traffic |
| `web/` | UI (SVG, no build step, no external libraries); strings in `web/i18n.js` (English, Russian) |
| `charts/replaymap/` | the Helm chart |
| `scripts/release.sh` | the release, see [CONTRIBUTING.md](CONTRIBUTING.md) |

```bash
gofmt -l . && go vet ./... && go test ./...
```

## License

[Apache License 2.0](LICENSE).
