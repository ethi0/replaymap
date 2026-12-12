# Monitoring replaymap itself

replaymap watches your system; this page is about watching replaymap. It serves three addresses on its HTTP port
besides the page. With `-base-path` they answer both under the prefix and at the root.

| | |
|---|---|
| `GET /healthz` | liveness: the process answers |
| `GET /readyz` | readiness: `200` while frames are being built, `503` otherwise |
| `GET /metrics` | its own metrics in the Prometheus text format |

## Readiness

Ready means one thing: the main loop produces frames — the last one is not older than five frame lengths, or 10 seconds
when that is more. Before the first frame, and when the loop is stuck, `/readyz` answers `503`.

The sources and the disk are deliberately **not** part of it. When Prometheus does not answer, a node cannot be
read or the history volume is full, the live map is still the thing you want to look at — taking the pod out of
the Service at that moment would hide it. Those failures are in the metrics and the alerts below.

The Helm chart and the example manifests use `/readyz` for the readiness probe and `/healthz` for liveness: a
stuck loop makes the pod unready and raises an alert, it does not restart the pod.

## Metrics

`/metrics` has no login, like the page itself: whoever can open the map can read it. It holds nothing the map does
not show — node names and counters.

| Metric | Meaning |
|---|---|
| `replaymap_build_info{version}` | always 1; the version |
| `replaymap_frames_total` | frames built |
| `replaymap_last_frame_timestamp_seconds` | time of the last frame; 0 before the first |
| `replaymap_frame_interval_seconds` | the configured `tick` |
| `replaymap_frame_build_seconds_total` | time spent building frames; `rate()` of it over `rate(replaymap_frames_total)` is the average time per frame — it should stay well under the tick |
| `replaymap_scrapes_total{node}`, `replaymap_scrape_failures_total{node}` | attempts to read a node's address directly (`http`, `tcp`, `scrape` probes) and those that failed |
| `replaymap_prometheus_queries_total{result}` | queries to the Prometheus API, `ok` and `error`; present only with a `prometheus` section |
| `replaymap_prometheus_last_success_timestamp_seconds` | time of the last query that succeeded; 0 if none has |
| `replaymap_nodes`, `replaymap_discovered_nodes` | nodes on the map; those found from calls |
| `replaymap_discover_dropped_total` | call ends not added because `discover.limit` was reached |
| `replaymap_config_reloads_total{result}` | config reloads, `ok` and `error` |
| `replaymap_config_last_reload_successful` | 0 when the file has changed and could not be applied |
| `replaymap_config_last_reload_success_timestamp_seconds` | when the running config was applied |
| `replaymap_history_bytes`, `replaymap_history_oldest_timestamp_seconds` | size of the history on the disk and the start of its oldest hour |
| `replaymap_history_write_errors_total` | frames that could not be written |
| `replaymap_stream_clients` | open pages |
| `go_goroutines`, `go_memstats_heap_alloc_bytes`, `go_memstats_sys_bytes`, `process_start_time_seconds` | the process |

Per-node series start from zero when the config is reloaded.

For scale: with 41 nodes probed directly every second replaymap spends about a quarter of a second on a frame —
nearly all of it waiting for answers — and holds 36 MB of memory.

### The state of the map

Of the map itself replaymap exports only whether a node is up:

| Metric | Meaning |
|---|---|
| `replaymap_node_up{node}` | 1 when at least one replica answers, 0 when none does |
| `replaymap_node_replicas_up{node}`, `replaymap_node_replicas_wanted{node}` | replicas that answer and replicas expected |

A node whose state is not known (an optional node that has never answered, a node read from a Prometheus that does
not answer) and a node without checks have no series — absent is not "down".

Calls, errors and latency are not exported: they come from metrics your Prometheus already has, and an alert
belongs on those. `replaymap_node_up` is there for an alert in terms of the map, for example

```yaml
- alert: MapNodeDown
  expr: replaymap_node_up == 0
  for: 5m
```

## Alerts

[`examples/prometheus/alerts.yml`](../examples/prometheus/alerts.yml) is a rules file for Prometheus; the Helm
chart has the same rules as a `PrometheusRule` (`metrics.prometheusRule.enabled`) and a `ServiceMonitor`
(`metrics.serviceMonitor.enabled`) for the Prometheus Operator.

| Alert | Fires when | What to do |
|---|---|---|
| `ReplaymapDown` | Prometheus cannot scrape replaymap for 5 minutes | the map is probably down: look at the pod |
| `ReplaymapFramesStalled` | no frame for over a minute | the loop is stuck; restart, keep the log |
| `ReplaymapScrapeFailing` | over half of the attempts to read a node fail for 15 minutes | the node is down, or its address, credentials or TLS in `replaymap.yml` are wrong; the log names the reason |
| `ReplaymapPrometheusFailing` | no successful query to the Prometheus API for 5 minutes | nodes read from it show "no data"; the log names the reason |
| `ReplaymapHistoryNotWritten` | frames fail to be written | the volume is full or read-only; the live map still works |
| `ReplaymapConfigNotApplied` | a changed config did not parse | the previous one runs; `replaymap -check` shows the error |
| `ReplaymapDiscoverLimit` | `discover.limit` is reached | a label with unbounded values is used as a node name, or the limit is too low |

`ReplaymapScrapeFailing` also fires for a node that is simply down — if you already alert on that from its own
metrics, drop this rule.
