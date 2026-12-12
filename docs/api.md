# HTTP API

Everything is `GET`, without a login. With `-base-path /replaymap` the addresses below live under the prefix
(`/replaymap/api/config`); `/healthz`, `/readyz` and `/metrics` answer at the root as well.

| | |
|---|---|
| `/api/config` | topology and parameters for the UI, see below |
| `/api/history?from=&to=&step=` | frames of an interval, see below |
| `/api/stream` | SSE, frame after frame; starts with an `event: config` carrying the current `version` — a page loaded with another one reloads itself. The same event is sent when the config is reloaded or the set of discovered nodes changes |
| `/healthz` | liveness: the process answers |
| `/readyz` | readiness: `200` while frames are being built — see [monitoring.md](monitoring.md) |
| `/metrics` | replaymap's own metrics — see [monitoring.md](monitoring.md) |

## Config

```
{"title": "shop", "lang": "en", "tick_ms": 1000, "fade": 8, "app": "0.10.3", "chart": "0.10.3",
 "grafana_url": "...", "demo": true, "version": "5f0c…",
 "nodes": [{"id": "api", "title": "api", "kind": "service", "tier": 1, "replicas": 3, "group": "shop",
            "tags": ["core"], "note": "...", "needs": ["redis"], "relay": "...", "slow_us": 500000,
            "probed": true, "has_role": true, "found": true, "gauge": {"name": "lag", "unit": "s", "warn": 30}}]}
```

`version` changes when the topology or the UI files change. `app` is the version of replaymap, `chart` — of the Helm
chart, when it was installed with one. Of a node: `slow_us` is the latency threshold for calls into it, in
microseconds; `probed` marks an external node with reachability checks; `found` — a node made by `discover`.
Empty fields are left out. Addresses, credentials and rules are not in the answer.

## History

`from` and `to` are unix milliseconds; without them the answer is the last ten minutes. `step=0` returns the frames
as they were written; a larger `step` (ms) merges them: calls are summed, a node gets its worst state, a link its
worst latency. One answer holds at most 3000 frames — the step grows if needed, and the one used is returned:

```
{"step_ms": 5000, "frames": [ ... ]}
```

The first frame of an answer is always a key frame, so an answer can be drawn on its own; a merged frame holds
all nodes. A request for seven days reads every hour of the history; it takes seconds.

## Frame

The same object is a line of a history file, an element of `frames` and the `data` of a stream message.

```
{"t": ms, "k": key frame,
 "n": {node: {"u": alive, "w": expected, "x": no data, "h": has a gauge value, "v": the value, "r": role}},
 "e": [[from, to, ok, failed, latency_us?]],
 "s": [[from, to, when, ok, failed, latency_us?]]}
```

- `n` in a regular frame holds only the nodes whose state changed; a key frame (`"k": true`, every 60 frames) holds
  all of them.
- `e` are the calls of this frame. The latency element is present only when it is known; it is the p95 in
  microseconds.
- `s` is in key frames only: the links already known, each with the time and the numbers of its last calls. This is
  what lets a page opened in the middle of the history draw the grey lines.
- `x`, `h`, `v`, `r` and `k` are left out when false or empty.

The first frame of a stream is a key frame with the current state, so a client that connects or reconnects is in
step at once; it has the time of the newest frame, which the client may already have. A client that reads too
slowly misses frames; the next frame it gets is then a key frame.

## Embedding into Grafana

Add a text panel with an iframe pointing at `http://<replaymap>/?embed=1&theme=dark` — the graph and the scrubber
without the header and the side lists. Grafana strips iframes unless `GF_PANELS_DISABLE_SANITIZE_HTML=true` is set —
with that flag any user with the Editor role can put arbitrary HTML/JS into a text panel, so weigh it. On its side
replaymap allows embedding only from the origins listed in `-frame-ancestors`; by default that is the same origin
only, so name Grafana there: `-frame-ancestors "'self' https://grafana.example.com"`.
