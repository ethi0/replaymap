# HTTP API

| | |
|---|---|
| `GET /api/config` | topology and parameters for the UI; `version` changes when the topology or the UI files change |
| `GET /api/history?from=&to=&step=` | frames of an interval (unix ms); `step=0` — as written, otherwise merged; at most 3000 frames, the step grows if needed and is returned in `step_ms` |
| `GET /api/stream` | SSE, frame after frame; starts with an `event: config` carrying the current `version` — a page loaded with another one reloads itself |
| `GET /healthz` | liveness |
| `GET /readyz` | readiness: `200` while frames are being built — see [monitoring.md](monitoring.md) |
| `GET /metrics` | replaymap's own metrics — see [monitoring.md](monitoring.md) |

Frame:

```
{"t": ms, "k": key frame, "n": {node: {"u": alive, "w": expected, "x": no data, "h": has a gauge value, "v": the value}},
 "e": [[from, to, ok, failed, latency_us?]], "s": [[from, to, when, ok, failed, latency_us?]]}
```

In a regular frame `n` holds only changes; a key frame holds all nodes and `s` (links already known). The latency
element is present only when it is known; it is the p95 in microseconds.

## Embedding into Grafana

Add a text panel with an iframe pointing at `http://<replaymap>/?embed=1&theme=dark`. Grafana strips iframes unless
`GF_PANELS_DISABLE_SANITIZE_HTML=true` is set — with that flag any user with the Editor role can put arbitrary
HTML/JS into a text panel, so weigh it. On its side replaymap allows embedding only from the origins listed in
`REPLAYMAP_FRAME_ANCESTORS`.
