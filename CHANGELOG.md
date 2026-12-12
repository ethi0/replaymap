# Changelog

## 0.10.3 — 2026-12-12

- Fixed: `REPLAYMAP_RETENTION` or `REPLAYMAP_FORGET` with a value that does not parse (`30d`) was silently replaced
  by the default — a week of history instead of the month asked for. It is now a startup error that names the
  variable.
- Durations take whole days in front: `30d`, `1d12h` — in the flags, the variables and the config.
- Fixed: after the live stream reconnected, or when a page read it too slowly, a node could keep its old state on
  the map until the next key frame — up to a minute at `tick: 1s`, ten at `tick: 10s`. A stream now starts with
  the current state, and a page that missed a frame gets the state in full with the next one.
- Fixed: over plain HTTP the `Host` header of a probe carried the IP address, so a target behind a proxy that
  routes by name answered 404 or with another site. It now carries the name of the address, as over HTTPS.
- Fixed: a node `id` with `>` passed the config check and then lost its links on the page. Such an id is now a
  config error, as is one longer than 80 characters or with control characters.

## 0.10.2 — 2026-12-12

- Fixed: a name with both IPv4 and IPv6 addresses was counted as two replicas per instance (`2/1` in a dual-stack
  cluster). Such a name is now polled over IPv4.
- Fixed: a node with an `http` and a `tcp` address on one host showed two replicas. The `tcp` address is now a
  second check of the same replica: it is alive when both answer.
- Every reason a probe fails for is logged, not only HTTP errors: a name that does not resolve, a refused
  connection, an answer that did not fit into the frame.

## 0.10.1 — 2026-12-12

- Fixed: a series missing from one answer (an exporter that answered in part, a series Prometheus dropped for
  one poll) was counted from zero when it came back — its whole value became the calls of one frame. Its last
  value is now remembered for an hour.
- Fixed: when the history file could not be created, live frames carried no node states. Frames are now whole
  without the disk, each of them a key frame, and the write error is logged once a minute instead of every frame.
- The release process is in the repository: `scripts/release.sh`, described in `CONTRIBUTING.md`. Issue templates.

## 0.10.0 — 2026-12-11

- `/metrics`: replaymap's own metrics — frames, reading of nodes and of the Prometheus API, history on the disk,
  config reloads, discovered nodes, open pages. Of the map itself: `replaymap_node_up{node}` and the replica counts.
- `/readyz`: ready while frames are being built. Sources and the disk are not part of it.
- Ready-made alerts about replaymap itself: `examples/prometheus/alerts.yml`.
- Chart: the readiness probe uses `/readyz`; optional `ServiceMonitor` and `PrometheusRule`
  (`metrics.serviceMonitor.enabled`, `metrics.prometheusRule.enabled`).

## 0.9.0 — 2026-12-11

- The config is re-read without a restart when the file changes (checked every few seconds, at once on `SIGHUP`).
  History and discovered nodes stay, open pages reload. A file that does not parse leaves the running config.
- `-base-path` / `REPLAYMAP_BASE_PATH`: the map can be served under a path prefix (`/replaymap/`).
- Chart: `basePath`; a changed `config` no longer restarts the pod.

## 0.8.0 — 2026-12-11

- Holes in the history are shown: where frames are missing for longer than a few frames, the activity strip has a
  dashed amber line, the event log says for how long, and so does the frame counter on the frame after the hole.

## 0.7.0 — 2026-12-11

- A link to a moment: while the map is paused the address of the page carries the frame (`at`), the history window
  (`win`, `to`) and the selection (`sel`); opening it shows the same frame.

## 0.6.1 — 2026-12-11

- The page header shows the version of replaymap and, when installed with the Helm chart, the version of the chart.

## 0.6.0 — 2026-12-11

- A link into a node that is down is drawn as a red dotted line when no calls are measured on it. Before, a link
  counted only on the called side went grey exactly when its target failed. The rule works on recorded history too.

## 0.5.0 — 2026-12-11

- Discovered nodes: with the `discover` section an end of a call that names no node becomes a node instead of
  being dropped, so a map can start from the rules alone. With a Prometheus source and `discover.targets` such a
  node gets its replicas from the targets named like it. Discovered nodes are placed by who calls whom, survive a
  restart and are forgotten after the retention period.
- An open page reloads itself when the set of nodes changes.
- Prometheus is polled twice per `every`: with equal periods a whole interval of calls could go unseen.
- A config without nodes is valid.

## 0.4.0 — 2026-12-11

- Prometheus as the source: the `prometheus` section and `probe.prom` selectors read replicas, calls, gauges and
  roles from the query API of an existing Prometheus (or Thanos, VictoriaMetrics, Mimir) with one query per poll.
  Calls of a poll interval are spread evenly over the frames until the next poll.
- `probe.up_metric`: the series that tells a store behind an exporter is alive (`pg_up`, `redis_up`).
- Series that belong to no node feed the rules that take both ends from labels — service mesh metrics.

## 0.3.0 — 2026-12-11

- Metrics behind authentication and TLS: `https://` addresses and named `auth` profiles with a bearer token, basic
  auth, extra headers, a CA and a client certificate. Secrets are files, re-read on every request.
- The reason a scrape fails (`HTTP 401`, a certificate error) is logged, once per address.
- A malformed probe address is a startup error; it used to be skipped silently.
- Chart: `extraVolumes`, `extraVolumeMounts`, `serviceAccountName`, `automountServiceAccountToken`.

## 0.2.0 — 2026-12-11

- Helm chart: `oci://ghcr.io/ethi0/charts/replaymap` ([charts/replaymap](charts/replaymap)). The chart is released
  together with replaymap and carries the same version.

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
