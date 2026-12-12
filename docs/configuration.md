# Configuration

## `replaymap.yml`

A typo in a key or a reference to a node that does not exist is a startup error, not a silent skip. Validate
without starting: `replaymap -config replaymap.yml -check`. A running replaymap re-reads the file when it changes
(it looks every few seconds; `SIGHUP` forces it at once): the map continues with the new topology, open pages
reload themselves, history stays. Counters are read afresh, so the first frame after a reload carries states only.
A changed file that does not parse is reported in the log and the running config stays. Flags are not re-read.
A full example: [`replaymap.example.yml`](../replaymap.example.yml).

| Section | |
|---|---|
| `title`, `lang`, `tick`, `fade`, `down_after`, `slow` | the page and the frame, below |
| `nodes` | what is on the map and how each node is checked, below |
| [`auth`](#authentication-and-tls-auth) | credentials and TLS for fetching metrics |
| [`prometheus`](#prometheus-as-the-source-prometheus) | read everything from a Prometheus server instead of the services |
| [`discover`](#discovered-nodes-discover) | make nodes out of the ends of calls |
| [`calls`](#rules-calls) | rules that turn counters and histograms into links |
| [`gauges`](#values-on-nodes-gauges) | a current value shown on a node |
| [`roles`](#roles) | primary / standby, read from a metric |

```yaml
title: shop       # page header (environment name)
lang: en          # UI language: en (default) or ru; ?lang=ru overrides it in a browser
tick: 1s          # frame length (default 1s, minimum 200ms)
fade: 8           # frames of silence before a line turns grey; also how long a latency stays attached to an edge
down_after: 2     # frames a replica may stay silent before it counts as dead
slow: 500ms       # latency threshold for the amber highlight; absent = no highlight

nodes:
  - id: orders                # unique name; used in rules and stored in history
    title: orders             # label (defaults to id)
    note: api                 # small caption
    kind: service             # service | worker | store | external
    group: orders             # domain: a service, its workers and its database share a group
    tags: [core, critical]    # free labels across groups; the map can focus on a tag (see Tags below)
    tier: 1                   # graph column, left to right; the order inside a column is chosen automatically
    replicas: 3               # expected replicas (default 1)
    optional: true            # "no data" instead of "offline" until the node answers for the first time
    slow: 50ms                # overrides the global threshold for calls INTO this node
    probe:
      http: ["orders:8080/metrics"]   # liveness check + reading of counters
      tcp:  ["orders-db:5432"]        # only checks that the port accepts connections
      scrape: ["orders-db-exporter:9187/metrics"]   # metrics only: says nothing about the node being alive
      auth: mesh                      # credentials for http and scrape, see "Authentication and TLS"
      # prom: { job: orders }         # instead of http and scrape: take the node from Prometheus,
      # up_metric: pg_up              #   see "Prometheus as the source"
    needs: [orders-db, redis]         # declared dependencies: dashed until the first call
    relay: orders-db                  # whatever reaches this node is drawn onwards (pgbouncer → postgres)
```

- A `service`, `worker` or `store` needs a probe: `http`, `tcp` or `prom`. Something you cannot check is
  `kind: external`.
- An address is `host:port/path` for `http` and `scrape` (`http://` is implied, `https://` is written out) and
  `host:port` for `tcp`. The port is always given.
- An `id` is stored in the history and in links to the page: keep it short and stable. It is 1 to 80 characters,
  does not start with `$` and has no `>` or control characters; anything else is a config error.

`kind: external` nodes are somebody else's: clients, third-party APIs, cloud endpoints, services known only from
traces. Without a probe such a node has no state and only receives edges. With one it is checked for reachability and
turns red when the check fails:

```yaml
  - id: payments
    kind: external
    probe:
      url: ["https://api.payments.example/"]   # full http(s) URL; any answer below 500 means reachable
      tcp: ["smtp.example.com:587"]            # or: the port accepts a connection
      every: 60s                               # interval between checks (default 60s, minimum 5s)
```

These checks do not follow the frame rate: an address is asked once per `every`, in the background, with a 10 s
timeout, and the last result is shown until the next one. A `401` or `404` to an anonymous `GET` is an answer, so
the API is up; a DNS or TLS failure, a refused connection, a timeout or a `5xx` is not. Each address is one
"replica": two addresses with one failing show the node as partially up. Until the first result the node has no
data. Pick a cheap URL — a status or documentation page rather than a method that returns megabytes or is rate
limited. The check tells that the service is reachable **from where replaymap runs**; whether your calls succeed is
still shown by the edges.

**Replicas.** A name in `probe` is resolved to all of its IPs; every IP is one replica and is polled separately.
Several addresses in one list add up.

- A name that has both IPv4 and IPv6 addresses (a dual-stack cluster gives every pod one of each) is polled over
  IPv4 only, so an instance is not counted twice.
- A `tcp` address on the same host name as one of the node's `http` addresses is a second check of the same
  replicas, not more replicas: `http: ["app:8080/metrics"], tcp: ["app:5432"]` is one replica per IP of `app`,
  alive when both answer. On different host names the two lists add up as before.

**When a probe fails**, the reason is in the log of replaymap, once per address and then again every five minutes
or when it changes: the name does not resolve, the connection is refused, the answer is an error status, or there
was no answer within the frame. A probe has to fit into one `tick`; for an exporter that takes longer, raise
`tick` or read the node from Prometheus.

**Limits.** A probe gets one frame minus 100 ms. Of a `/metrics` answer the first 8 MB are read. A replica that
has not answered for a minute is forgotten together with its counters; when it comes back, its first poll only
remembers the values.

**Exporters.** replaymap never logs in to a database. What a store knows about itself (replication lag, queries passed
on by a pooler) is read from the exporter standing next to it: put the exporter into `probe.scrape`. Its series are
available to `calls` and `gauges` rules as if they came from the node, but the exporter is not a replica: the node
is alive only if its own `http`/`tcp` address answers. A name that resolves to several exporters is read in full.

### Authentication and TLS: `auth`

By default metrics are fetched over plain HTTP without credentials. An address that starts with `https://` is
fetched over TLS; credentials and TLS settings live in named profiles:

```yaml
auth:
  default:                              # a profile named "default" applies to every node that names no other
    bearer_token_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls:
      ca_file: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
  legacy:
    basic_auth: { username: scraper, password_file: /etc/replaymap/secrets/legacy-password }
  mesh:
    headers: { X-Scope-OrgID: team-a }  # extra request headers
    tls:
      ca_file: /etc/replaymap/mesh/ca.crt
      cert_file: /etc/replaymap/mesh/tls.crt   # client certificate (mTLS) and its key
      key_file: /etc/replaymap/mesh/tls.key
      server_name: metrics.internal     # name expected in the certificate; defaults to the host of the address
      insecure_skip_verify: false       # true turns the certificate check off

nodes:
  - { id: api,    kind: service, probe: { http: ["https://api-pods.shop.svc:8443/metrics"] } }              # default
  - { id: old,    kind: service, probe: { http: ["old:8080/metrics"], auth: legacy } }
  - { id: orders, kind: service, probe: { http: ["https://orders-pods.shop.svc:8443/metrics"], auth: mesh } }
  - { id: public, kind: service, probe: { http: ["public:8080/metrics"], auth: none } }                     # no credentials
```

- A profile is used for the node's `http` and `scrape` addresses. `tcp` probes and the reachability checks of
  external nodes send nothing.
- Secrets are never written in the config: tokens and passwords are files, read on every request, so a rotated
  token (a Kubernetes service account token, for example) is picked up without a restart. A client certificate is
  read on every handshake. The CA file is read once.
- Every replica is still dialled by its IP address. Over HTTPS the certificate is checked against the host name
  of the address (or `server_name`). The `Host` header carries the name and the port of the address as written,
  over HTTP and HTTPS alike, so a target behind a proxy that routes by name is reached.
- A profile named `none` cannot be declared: `auth: none` on a node means "no credentials".
- `bearer_token_file` and `basic_auth` are mutually exclusive.
- A refused request (`HTTP 401`, a certificate error) looks like a dead replica on the map; the reason is in
  replaymap's log (see "When a probe fails" above).

### Prometheus as the source: `prometheus`

Instead of scraping the services itself, replaymap can read the same series from a Prometheus server that already
collects them (or anything with the Prometheus query API: Thanos, VictoriaMetrics, Mimir). It then needs network
access to that server only. A full example: [`examples/prometheus/replaymap.yml`](../examples/prometheus/replaymap.yml).

```yaml
prometheus:
  url: http://prometheus.monitoring.svc:9090
  every: 30s                    # the scrape interval of the server (default 15s; at least one frame and 1s)
  auth: default                 # a profile from the auth section, when the API needs credentials or TLS settings
  selector: 'namespace="shop"'  # extra label matchers added to every query, without braces

nodes:
  - id: api
    kind: service
    replicas: 3
    probe:
      prom: { job: api }        # labels that select the node's targets (regex on the whole value)
  - id: postgres
    kind: store
    probe:
      prom: { job: postgres-exporter }
      up_metric: pg_up          # the series that says "alive" (non-zero); defaults to up
```

- **Replicas.** Every target selected by `probe.prom` is one replica (by its `instance` label); it is up when its
  `up` series is 1. For a store behind an exporter `up` only says that the exporter answers — name the exporter's
  own series in `up_metric` (`pg_up`, `redis_up`, `mysql_up`).
- **Metrics.** The series of those targets are the node's metrics: `$self` in a rule is the node, `on:`, `gauges`
  and `roles` work as with a scraped node. A series is given to the first node whose selector matches it, so
  selectors should not overlap.
- **Series that belong to no node** are still used by rules that take both ends from labels and have no `on:` —
  this is how service mesh metrics are read (`from: $label.source_workload, to: $label.destination_workload`).
- **Mixing.** `probe.prom` together with `probe.tcp`: the TCP check decides whether the node is alive, Prometheus
  only supplies its series. `probe.prom` cannot be combined with `http` or `scrape` on one node; different nodes
  may use different sources.
- **One query per poll** (`POST /api/v1/query`) asks for the current value of every series named in the rules,
  whatever the number of nodes. replaymap polls twice per `every`, so that a scrape is never missed, and waits for
  an answer for `every`, at most 10 s. Narrow the query with `selector` on a large server.
- **Credentials.** The `default` profile is not applied to the Prometheus API: name the profile in
  `prometheus.auth`. `probe.auth` is for `http` and `scrape` addresses and cannot be set on a `prom` node.
- **Time resolution.** Prometheus learns new values once per scrape, so the calls of one poll interval are known
  only at its end. replaymap spreads them evenly over the frames until the next poll: the map is one interval
  behind and shows the average pace of the interval, not second-by-second bursts. Latency is the p95 of the
  interval. With `every` much shorter than the scrape interval lines blink; with a longer one the delay grows.
- **When Prometheus does not answer**, the nodes it decides show "no data" rather than "offline" after one and a
  half intervals; the reason is in replaymap's log.

### Discovered nodes: `discover`

Without this section a `$label` value that names no node is dropped, and every node has to be written by hand.
With it, such a value becomes a node, so a map can start from the rules alone
([`examples/prometheus/discover.yml`](../examples/prometheus/discover.yml)):

```yaml
prometheus: { url: "http://prometheus.monitoring.svc:9090", every: 30s }
discover:
  targets: job        # optional, needs prometheus: see below
  limit: 200          # most nodes to discover (default 200)
calls:
  - { metric: dep_calls_total, from: $label.job, to: $label.dep, fail: { result: error } }
```

- **What becomes a node.** Any end of a call — `from` or `to` taken from a label — that is neither a node id nor
  an `alias` key. Things that take part in no call do not appear, so the map is not flooded with every target
  Prometheus knows.
- **What a discovered node looks like.** A dashed box without a state, like a hand-written `kind: external` node:
  replaymap knows it is called, not whether it is alive. Its column is chosen from the calls: one to the right of
  whoever calls it.
- **`targets`.** With a Prometheus source, a discovered node whose id equals a value of this label on the `up`
  series is drawn as a service with replicas: as many as Prometheus has targets with that value, up when `up` is 1.
  Use the label that carries the same names as the call ends: `job`, `service`, `container`, `app`.
- **Mixing with hand-written nodes.** Nodes from the config always win and keep their columns, groups, tags, gauges
  and thresholds; discovery only fills in what they do not cover. A good path: start with rules alone, look at the
  map, then write down the nodes that deserve a title, a group or a probe of their own.
- **Discovery works without Prometheus too** — for the label values of directly scraped counters; `targets` is
  then not available and all discovered nodes are bare call ends.
- **Stability.** Discovered nodes are remembered in `<data>/discovered.json` and survive a restart. A node whose
  series have not been seen for the retention period is forgotten. An open page reloads itself when the set of
  nodes changes.
- **`limit`** protects from a label with unbounded values (a URL, a user id): past it new values are dropped and
  a line in the log says so. A value longer than 80 characters or containing `>` is never taken.

### Rules: `calls`

Every rule maps a counter and/or a histogram to an edge.

```yaml
calls:
  - metric: http_requests_total     # counter: its increase per frame = number of calls
    latency: http_client_seconds    # histogram base name (without _bucket): p95 per frame = latency of the edge
    on: [app, admin]                # nodes to take it from (empty — every node with an http probe)
    from: clients                   # a node id, $self (the node the metric was scraped from) or $label.<name>
    to: $self                       # both ends default to $self
    match: { method: "GET|POST" }   # use the series only if these labels match (regex on the whole value)
    skip:  { route: "/healthz" }    # drop the series if any of these match
    fail:  { status: "5.." }        # the series counts as failures if all of these match
    as: fail                        # the whole counter is failures (for *_errors_total)
    alias: { pg: pgbouncer }        # label value → node id
```

- `metric` and `latency` may be used together or separately; at least one is required.
- `as: total` is for a counter that includes failures counted by another rule with `as: fail` (successes = total −
  failures). This is how OpenTelemetry service-graph metrics are shaped.
- Histogram bounds are expected in seconds (the Prometheus convention). Latency is the 95th percentile of the calls
  of one frame, estimated the way `histogram_quantile` does it, so its precision is the bucket width.
- The first poll of a replica only remembers the values. A counter that went down is counted from zero (the process
  restarted), and so is a series seen for the first time. A series that is missing from an answer and comes back
  within an hour continues from its last value.
- A `$label` value that is neither a node id nor an `alias` key is dropped — or becomes a node when `discover`
  is on.

### Values on nodes: `gauges`

A gauge is a current value shown on a node — replication lag, queue length. It is not a call and draws no edge.

```yaml
gauges:
  - metric: pg_replication_lag_seconds   # gauge series, read from the node's http and scrape addresses
    on: [orders-db-replica]              # required; a node takes at most one gauge
    name: lag                            # caption (defaults to the metric name)
    unit: s                              # "s" prints a duration; anything else is appended to the number
    warn: 30                             # the node turns amber when the value reaches this; absent = never
    match: { slot: "main" }              # use the series only if these labels match
```

- When several series match (several exporters, several label sets), the highest value is shown.
- The value is rounded to two significant digits (never finer than 0.1) and stored in history with the node state;
  merged frames of a long window keep the highest value of the interval.
- If the exporter stops answering, the value disappears after `down_after` frames; the node state is not affected.

## Tags

A group answers "which domain does the node belong to" and a node has one. Tags answer any other question and a
node may carry several: what the node is in the system (`core`, `modules`, `data`, `cache`, `ext-api`, `exchange`),
how critical it is, who owns it. A tag is one word.

```yaml
nodes:
  - { id: orders,   kind: service,  tags: [core], probe: { http: ["orders:8080/metrics"] } }
  - { id: postgres, kind: store,    tags: [data], probe: { tcp: ["db:5432"] } }
  - { id: redis,    kind: store,    tags: [cache], probe: { tcp: ["redis:6379"] } }
  - { id: payments, kind: external, tags: [ext-api], probe: { url: ["https://api.payments.example/"] } }
```

Every tag becomes a button under the group buttons, with the number of nodes it marks, in the order the tags first
appear in the config. A click puts the tagged nodes and their links in focus and dims the rest; a second click
clears it. `?tag=core` in the address opens the map focused on that tag — useful for an embedded panel. Tags are
also shown in the node's tooltip and details.

## Roles

Two nodes of one database look the same on the map. A role says which is which, and it is read from a metric rather
than written in the config, so it follows a failover:

```yaml
roles:
  - metric: pg_replication_is_replica   # read from the node's http and scrape addresses
    on: [orders-db, orders-db-replica]  # required; a node takes at most one role
    values: { "0": primary, "1": standby }   # metric value → text; a value not listed shows no role
    match: { server: "main" }           # use the series only if these labels match
```

The role is printed on the node (in place of `note`), in the node list and in the details; a change of role is an
event in the log. It is stored in history with the node state. Give both nodes the same `title` (`postgres`) and
drop the static `note`: after a failover a note would be wrong.

## Flags and environment

| Flag / variable | Default | |
|---|---|---|
| `-config` / `REPLAYMAP_CONFIG` | `replaymap.yml` | topology |
| `-version` | — | print the version and exit |
| `-check` | — | validate the config and exit: `replaymap.yml: ok, 12 nodes, 3 rules`, or the error and a non-zero status |
| `-listen` / `REPLAYMAP_LISTEN` | `:9120` | HTTP address |
| `-data` / `REPLAYMAP_DATA` | `data` | history directory |
| `-retention` / `REPLAYMAP_RETENTION` | `168h` | how long history is kept |
| `-forget` / `REPLAYMAP_FORGET` | `24h` | silence after which a link disappears from the graph |
| `-grafana-url` / `REPLAYMAP_GRAFANA_URL` | — | "Grafana ↗" link in the header |
| `-frame-ancestors` / `REPLAYMAP_FRAME_ANCESTORS` | `'self'` | who may embed the page in an iframe (CSP `frame-ancestors`): `'self' https://grafana.example.com` |
| `-base-path` / `REPLAYMAP_BASE_PATH` | — | path prefix the page is served under (`/replaymap`), for a proxy that passes the prefix on; `/healthz`, `/readyz` and `/metrics` also stay at the root, and the root redirects to the prefix |
| `-demo` / `REPLAYMAP_DEMO` | off | made-up traffic along the `needs` of the config instead of polling; its frames go to `<data>/demo`, apart from the real history. The variable switches it on with any non-empty value |
| `REPLAYMAP_CHART_VERSION` | — | version of the Helm chart, set by the chart; shown in the page header next to the version of replaymap |

A flag wins over its variable. Durations are written the Go way — `168h`, `90m`, `36h30m` — and may start with
whole days: `30d`, `1d12h`. This holds for the flags, the variables and the config (`tick`, `slow`, `every`). A
duration that does not parse is a startup error, in a flag and in a variable alike.

Page parameters: `?embed=1` — graph and scrubber only, `?theme=dark|light`, `?lang=en|ru`, `?tag=core` — focus on a
tag.

**A link to a moment.** When the map is paused, the address of the page follows what is shown, so the address
bar is the link to send: `?at=<unix ms>` is the frame, `win` and `to` are the history window it was found in (seconds
and its end), `sel=<node>` or `sel=<from>><to>` is the selected node or link. Opened later, the link loads that
window — or ten minutes around the moment when there is no window — and stops on the frame. It works for as long
as the history is kept. Following live or playing back, the address stays clean.

## History

Every frame is appended to `<data>/YYYYMMDD-HH.jsonl` (one UTC hour per file). A closed hour is gzipped; files older
than the retention are removed. Every 60 frames a key frame with the full state is written, so history can be
opened at any point. The frame format is in [api.md](api.md).

- **Size.** A frame holds only what changed and the calls of that frame, so the size follows the traffic, not
  the number of nodes. Measured: 41 nodes with light traffic at one frame per second — 7 MB on disk for five
  days.
- **What else is in the directory.** `discovered.json` — the nodes found by `discover`; `demo/` — the frames of
  demo mode.
- **Without the disk** the live map still works: when a frame cannot be written, the page gets it all the same,
  the error is in the log once a minute and in `replaymap_history_write_errors_total`. That time is missing from
  the history.
- **A copy.** A closed hour (`*.jsonl.gz`) never changes and can be copied at any time.
- **A restart** leaves a hole for as long as replaymap was not running; the page marks it.

The image runs as a non-root user (65534) with a read-only root filesystem and writes to `/data` only.
