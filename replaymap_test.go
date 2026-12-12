package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestShippedConfigLoads(t *testing.T) {
	cfg, err := LoadConfig("replaymap.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.byID["pgbouncer"].Relay != "db" || cfg.byID["web"].Replicas != 2 {
		t.Fatalf("topology read wrong: %+v", cfg.byID["pgbouncer"])
	}
	if cfg.slowUS(cfg.byID["redis"]) != 20_000 || cfg.slowUS(cfg.byID["db"]) != 500_000 {
		t.Fatalf("slow thresholds: redis %d, db %d", cfg.slowUS(cfg.byID["redis"]), cfg.slowUS(cfg.byID["db"]))
	}
	if !cfg.metrics()["traces_service_graph_request_client_seconds_bucket"] {
		t.Fatalf("latency histogram is not scraped: %v", cfg.metrics())
	}
}

func TestConfigRejectsMistakes(t *testing.T) {
	for name, y := range map[string]string{
		"typo in a key":     "nodes:\n  - { id: a, kind: external, teir: 1 }",
		"unknown relay":     "nodes:\n  - { id: a, kind: store, probe: { tcp: ['a:1'] }, relay: b }",
		"relay loop":        "nodes:\n  - { id: a, kind: store, probe: { tcp: ['a:1'] }, relay: b }\n  - { id: b, kind: store, probe: { tcp: ['b:1'] }, relay: a }",
		"no probe":          "nodes:\n  - { id: a, kind: service }",
		"rule to nowhere":   "nodes:\n  - { id: a, kind: external }\ncalls:\n  - { metric: m, to: nope }",
		"tick too small":    "tick: 10ms",
		"empty rule":        "nodes:\n  - { id: a, kind: external }\ncalls:\n  - { from: a }",
		"as without metric": "nodes:\n  - { id: a, kind: external }\n  - { id: b, kind: external }\ncalls:\n  - { latency: h, from: a, to: b, as: total }",
		"unknown language":  "lang: de",
		"id with >":         "nodes:\n  - { id: 'a>b', kind: external }",
		"id with a newline": "nodes:\n  - { id: \"a\\nb\", kind: external }",
		"days after hours":  "tick: 1h1d",
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseSamples(t *testing.T) {
	body := `# HELP x y
app_http_requests_total{role="public",route="/a/{id}",method="GET",status="200"} 41
app_http_requests_total{role="public",route="/q\"uo\\te",method="GET",status="500"} 2 1700000000000
app_other_total 7
app_redis_errors_total 3
`
	got := parseSamples([]byte(body), map[string]bool{"app_http_requests_total": true, "app_redis_errors_total": true})
	if len(got) != 3 {
		t.Fatalf("%d lines, want 3: %+v", len(got), got)
	}
	if got[0].labels["route"] != "/a/{id}" || got[0].value != 41 {
		t.Errorf("first line: %+v", got[0])
	}
	if got[1].labels["route"] != `/q"uo\te` || got[1].value != 2 {
		t.Errorf("escaping: %+v", got[1])
	}
	if got[2].key != "app_redis_errors_total" || got[2].value != 3 {
		t.Errorf("no labels: %+v", got[2])
	}
}

// Full scenario: states, first call, failure, node outage, counter restart.
func TestCollectorScenario(t *testing.T) {
	var body atomic.Value
	body.Store("")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body.Load()) }))
	defer app.Close()
	appAddr := strings.TrimPrefix(app.URL, "http://")
	dbSrv := httptest.NewServer(http.NotFoundHandler()) // any open TCP port
	dbAddr := strings.TrimPrefix(dbSrv.URL, "http://")

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
tick: 1s
nodes:
  - { id: clients, kind: external }
  - { id: app, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: pgbouncer, kind: store, probe: { tcp: ["%s"] }, relay: db }
  - { id: db, kind: store, probe: { tcp: ["%s"] } }
  - { id: spare, kind: store, optional: true, probe: { tcp: ["127.0.0.1:1"] } }
calls:
  - { metric: http_total, from: clients, fail: { status: "5.." }, skip: { route: /healthz } }
  - { metric: dep_total, to: $label.dep, alias: { postgres: pgbouncer }, fail: { result: error } }
`, appAddr, dbAddr, dbAddr)))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	now := time.Unix(1_800_000_000, 0)
	step := func(metrics string) (map[string]NodeState, map[string]Edge) {
		body.Store(metrics)
		now = now.Add(time.Second)
		nodes, edges := c.Tick(context.Background(), now)
		m := map[string]Edge{}
		for _, e := range edges {
			m[e.From+">"+e.To] = e
		}
		return nodes, m
	}

	// Frame 1: states only; the counter's 100 is the past, not calls.
	nodes, edges := step(`http_total{route="/",status="200"} 100`)
	if len(edges) != 0 {
		t.Fatalf("the first scrape must not produce calls: %+v", edges)
	}
	if nodes["app"] != (NodeState{Up: 1, Want: 1}) || nodes["db"].Up != 1 {
		t.Fatalf("states: %+v", nodes)
	}
	if !nodes["spare"].Unknown || nodes["spare"].Up != 0 {
		t.Fatalf("an optional node that never answered must be \"no data\": %+v", nodes["spare"])
	}
	if _, ok := nodes["clients"]; ok {
		t.Fatal("an external node has no state")
	}

	// Frame 2: three requests; healthz is skipped, a new series counts from zero, relay draws db.
	_, edges = step(`http_total{route="/",status="200"} 103
http_total{route="/healthz",status="200"} 9
dep_total{dep="postgres",result="ok"} 2`)
	if e := edges["clients>app"]; e.OK != 3 || e.Fail != 0 {
		t.Fatalf("clients>app: %+v", e)
	}
	if e := edges["app>pgbouncer"]; e.OK != 2 {
		t.Fatalf("app>pgbouncer: %+v", edges)
	}
	if e := edges["pgbouncer>db"]; e.OK != 2 {
		t.Fatalf("relay pgbouncer>db: %+v", edges)
	}

	// Frame 3: silence.
	if _, edges = step(`http_total{route="/",status="200"} 103
http_total{route="/healthz",status="200"} 10
dep_total{dep="postgres",result="ok"} 2`); len(edges) != 0 {
		t.Fatalf("silence: %+v", edges)
	}

	// Frame 4: a 5xx and a dependency error; an unknown dependency is ignored.
	_, edges = step(`http_total{route="/",status="200"} 103
http_total{route="/",status="502"} 1
dep_total{dep="postgres",result="ok"} 2
dep_total{dep="postgres",result="error"} 4
dep_total{dep="mystery",result="ok"} 5`)
	if e := edges["clients>app"]; e.OK != 0 || e.Fail != 1 {
		t.Fatalf("5xx: %+v", e)
	}
	if e := edges["pgbouncer>db"]; e.Fail != 4 || len(edges) != 3 {
		t.Fatalf("dependency failure: %+v", edges)
	}

	// Frame 5: the counter restarted from zero → the increase is the new value.
	_, edges = step(`http_total{route="/",status="200"} 2`)
	if e := edges["clients>app"]; e.OK != 2 {
		t.Fatalf("counter restart: %+v", edges)
	}

	// db goes down: one missed frame is forgiven (down_after: 2), the second means offline.
	dbSrv.Close()
	nodes, _ = step(`http_total{route="/",status="200"} 2`)
	if nodes["db"].Up != 1 {
		t.Fatalf("one miss is not an outage yet: %+v", nodes["db"])
	}
	nodes, _ = step(`http_total{route="/",status="200"} 2`)
	if nodes["db"].Up != 0 || nodes["db"].Unknown {
		t.Fatalf("db must be offline: %+v", nodes["db"])
	}
}

func TestStoreHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir, 48*time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Minute 59: writing crosses a segment boundary.
	base := time.Date(2026, 11, 29, 21, 59, 0, 0, time.UTC)
	up, down := NodeState{Up: 1, Want: 1}, NodeState{Up: 0, Want: 1}
	for i := range 120 {
		nodes := map[string]NodeState{"app": up, "db": up}
		if i >= 70 && i < 75 {
			nodes["db"] = down
		}
		var edges []Edge
		switch {
		case i == 10:
			edges = []Edge{{From: "clients", To: "app", OK: 1}}
		case i >= 70 && i < 75:
			edges = []Edge{{From: "app", To: "db", Fail: 2, US: int64(1000 * (i - 68))}}
		case i >= 100:
			edges = []Edge{{From: "clients", To: "app", OK: 5}}
		}
		if _, err := st.Append(base.Add(time.Duration(i)*time.Second), nodes, edges); err != nil {
			t.Fatal(err)
		}
	}
	ms := func(i int) int64 { return base.Add(time.Duration(i) * time.Second).UnixMilli() }

	// The previous hour is gzipped in the background; reading works before and after.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "20261129-21.jsonl.gz")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the closed segment was not compressed")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Raw frames from the middle: the first is a key frame and knows the edge seen earlier.
	frames, step := st.Query(ms(72), ms(110), 0, 1000)
	if step != 0 || len(frames) != 39 || !frames[0].Key {
		t.Fatalf("%d frames, step %d, key %v", len(frames), step, frames[0].Key)
	}
	if frames[0].Nodes["db"] != down || frames[0].Nodes["app"] != up {
		t.Fatalf("state at the start of the window: %+v", frames[0].Nodes)
	}
	var known bool
	for _, s := range frames[0].Seen {
		known = known || (s.From == "clients" && s.To == "app" && s.T == ms(10) && s.OK == 1)
	}
	if !known {
		t.Fatalf("the key frame forgot an edge: %+v", frames[0].Seen)
	}
	if n := frames[3].Nodes["db"]; n != up { // second 75: db is back
		t.Fatalf("state change in a frame: %+v", frames[3])
	}

	// Merged by 30 s: calls summed, the db outage still visible, worst latency kept.
	frames, step = st.Query(ms(0), ms(119), 30_000, 1000)
	if step != 30_000 || len(frames) != 4 {
		t.Fatalf("%d intervals, step %d", len(frames), step)
	}
	if frames[2].Nodes["db"] != down || frames[3].Nodes["db"] != up {
		t.Fatalf("worst state within the interval: %+v / %+v", frames[2].Nodes, frames[3].Nodes)
	}
	if e := frames[2].Edges; len(e) != 1 || e[0].Fail != 10 || e[0].US != 6000 {
		t.Fatalf("sum of failures and worst latency: %+v", e)
	}
	if e := frames[3].Edges; len(e) != 1 || e[0].OK != 100 {
		t.Fatalf("sum of calls: %+v", e)
	}

	// Restart: a new store remembers known edges and their latency.
	st2, err := OpenStore(dir, 48*time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st2.st.Seen[[2]string{"app", "db"}]; !ok || e.US != 6000 {
		t.Fatalf("edges forgotten after a restart: %+v", st2.st.Seen)
	}

	// Retention: three days later the old segments are gone.
	if _, err := st2.Append(base.Add(72*time.Hour), map[string]NodeState{"app": up}, nil); err != nil {
		t.Fatal(err)
	}
	if segs := st2.segments(); len(segs) != 1 {
		t.Fatalf("old segments are still there: %v", segs)
	}
}

// Metrics as an OpenTelemetry Collector exports them: failures in a separate counter, plus a latency histogram.
func TestServiceGraphMetrics(t *testing.T) {
	var body atomic.Value
	body.Store("")
	col := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body.Load()) }))
	defer col.Close()

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
nodes:
  - { id: otelcol, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: api, kind: external }
  - { id: redis, kind: external }
calls:
  - { metric: sg_total, as: total, on: [otelcol], from: $label.client, to: $label.server, alias: { shop-api: api } }
  - { metric: sg_failed_total, as: fail, on: [otelcol], from: $label.client, to: $label.server, alias: { shop-api: api } }
  - { latency: sg_seconds, on: [otelcol], from: $label.client, to: $label.server, alias: { shop-api: api } }
`, strings.TrimPrefix(col.URL, "http://"))))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	now := time.Unix(1_800_000_000, 0)
	step := func(metrics string) map[string]Edge {
		body.Store(metrics)
		now = now.Add(time.Second)
		_, edges := c.Tick(context.Background(), now)
		m := map[string]Edge{}
		for _, e := range edges {
			m[e.From+">"+e.To] = e
		}
		return m
	}
	hist := func(b1, b2, b3, inf int) string {
		l := `client="shop-api",server="redis"`
		return fmt.Sprintf("sg_seconds_bucket{%s,le=\"0.001\"} %d\nsg_seconds_bucket{%s,le=\"0.01\"} %d\nsg_seconds_bucket{%s,le=\"0.1\"} %d\nsg_seconds_bucket{%s,le=\"+Inf\"} %d\n",
			l, b1, l, b2, l, b3, l, inf)
	}
	calls := func(total, failed int) string {
		return fmt.Sprintf("sg_total{client=\"shop-api\",server=\"redis\"} %d\nsg_failed_total{client=\"shop-api\",server=\"redis\"} %d\n", total, failed)
	}

	step(calls(50, 5) + hist(40, 48, 50, 50)) // the first scrape only primes

	// 20 calls, 2 failed; all in the first bucket → p95 = 0.95 ms.
	e := step(calls(70, 7) + hist(60, 68, 70, 70))["api>redis"]
	if e.OK != 18 || e.Fail != 2 || e.US != 950 {
		t.Fatalf("total minus failures, p95 in the first bucket: %+v", e)
	}

	// 5 calls under 1 ms, 5 between 10 and 100 ms → p95 = 10 + 90·0.9 = 91 ms.
	e = step(calls(80, 7) + hist(65, 73, 80, 80))["api>redis"]
	if e.OK != 10 || e.Fail != 0 || e.US != 91_000 {
		t.Fatalf("p95 interpolation: %+v", e)
	}

	// The histogram arrives one frame late: the last latency is still attached.
	e = step(calls(83, 7) + hist(65, 73, 80, 80))["api>redis"]
	if e.OK != 3 || e.US != 91_000 {
		t.Fatalf("latency kept while fresh: %+v", e)
	}

	// Slower than the highest finite bound: the answer is that bound.
	e = step(calls(84, 7) + hist(65, 73, 80, 81))["api>redis"]
	if e.US != 100_000 {
		t.Fatalf("+Inf bucket: %+v", e)
	}

	// After `fade` silent frames the latency is forgotten.
	for range cfg.Fade + 1 {
		step(calls(84, 7) + hist(65, 73, 80, 81))
	}
	if e = step(calls(85, 7) + hist(65, 73, 80, 81))["api>redis"]; e.OK != 1 || e.US != 0 {
		t.Fatalf("stale latency: %+v", e)
	}
}

// Frames without latency stay readable; an edge without latency keeps the short form.
func TestEdgeJSON(t *testing.T) {
	var old Edge
	if err := json.Unmarshal([]byte(`["app","redis",14,1]`), &old); err != nil || old.OK != 14 || old.Fail != 1 || old.US != 0 {
		t.Fatalf("old format: %+v, %v", old, err)
	}
	b, _ := json.Marshal(old)
	if string(b) != `["app","redis",14,1]` {
		t.Fatalf("short form: %s", b)
	}
	b, _ = json.Marshal(Edge{From: "a", To: "b", OK: 2, US: 350})
	var back Edge
	if err := json.Unmarshal(b, &back); err != nil || string(b) != `["a","b",2,0,350]` || back.US != 350 {
		t.Fatalf("with latency: %s, %+v, %v", b, back, err)
	}
	var seen Seen
	if err := json.Unmarshal([]byte(`["a","b",1700000000000,2,0]`), &seen); err != nil || seen.OK != 2 {
		t.Fatalf("old seen format: %+v, %v", seen, err)
	}
}

// An exporter next to a store is scraped for metrics but does not keep the node alive.
func TestScrapeAndGauge(t *testing.T) {
	var body atomic.Value
	body.Store("")
	exp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body.Load()) }))
	defer exp.Close()
	expAddr := strings.TrimPrefix(exp.URL, "http://")
	dbSrv := httptest.NewServer(http.NotFoundHandler())
	dbAddr := strings.TrimPrefix(dbSrv.URL, "http://")

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
tick: 1s
nodes:
  - { id: pgbouncer, kind: store, probe: { tcp: ["%s"], scrape: ["%s/metrics"] } }
  - { id: db, kind: store, probe: { tcp: ["%s"] } }
  - { id: standby, kind: store, probe: { tcp: ["127.0.0.1:1"], scrape: ["%s/metrics"] } }
calls:
  - { metric: queries_total, on: [pgbouncer], to: db, match: { database: shop } }
gauges:
  - { metric: lag_seconds, on: [standby], name: lag, unit: s, warn: 30 }
`, dbAddr, expAddr, dbAddr, expAddr)))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	now := time.Unix(1_800_000_000, 0)
	step := func(metrics string) (map[string]NodeState, []Edge) {
		body.Store(metrics)
		now = now.Add(time.Second)
		return c.Tick(context.Background(), now)
	}

	step("queries_total{database=\"shop\"} 10\nlag_seconds 0")
	nodes, edges := step("queries_total{database=\"shop\"} 17\nqueries_total{database=\"other\"} 5\nlag_seconds{slot=\"a\"} 1.234\nlag_seconds{slot=\"b\"} 47.3")
	if len(edges) != 1 || edges[0] != (Edge{From: "pgbouncer", To: "db", OK: 7}) {
		t.Fatalf("calls from a scrape address: %+v", edges)
	}
	if nodes["pgbouncer"] != (NodeState{Up: 1, Want: 1}) {
		t.Fatalf("a scrape address is not a replica: %+v", nodes["pgbouncer"])
	}
	// the standby does not answer: the exporter must not make it look alive
	if got := nodes["standby"]; got != (NodeState{Up: 0, Want: 1, Has: true, Val: 47}) {
		t.Fatalf("gauge: the highest series, two significant digits: %+v", got)
	}
	if nodes["db"].Has {
		t.Fatalf("a node without a gauge got a value: %+v", nodes["db"])
	}

	// the exporter is gone: the value is dropped after down_after frames
	exp.Close()
	step("")
	step("")
	if nodes, _ = step(""); nodes["standby"].Has {
		t.Fatalf("a stale gauge must disappear: %+v", nodes["standby"])
	}

	for v, want := range map[float64]float64{0: 0, 0.04: 0, 0.26: 0.3, 1.234: 1.2, 47.3: 47, 1234: 1200} {
		if got := roundGauge(v); math.Abs(got-want) > 1e-9 {
			t.Errorf("roundGauge(%v) = %v, want %v", v, got, want)
		}
	}
	if m := worse(NodeState{Up: 1, Want: 1, Has: true, Val: 3}, NodeState{Up: 0, Want: 1, Has: true, Val: 1}); m != (NodeState{Up: 0, Want: 1, Has: true, Val: 3}) {
		t.Errorf("worse: %+v", m)
	}

	for _, bad := range []string{
		"gauges:\n  - { metric: m, on: [db] }",                                        // no http or scrape address on the node
		"gauges:\n  - { metric: m, on: [standby] }\n  - { metric: k, on: [standby] }", // two gauges on one node
		"gauges:\n  - { metric: m }",
	} {
		raw := fmt.Sprintf("nodes:\n  - { id: db, kind: store, probe: { tcp: [\"x:1\"] } }\n  - { id: standby, kind: store, probe: { tcp: [\"x:1\"], scrape: [\"x:2/metrics\"] } }\n%s\n", bad)
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("config must be rejected: %s", bad)
		}
	}
}

// /api/config carries a version and every stream starts by naming it.
func TestConfigVersion(t *testing.T) {
	version := func(cfg *Config) string {
		srv := httptest.NewServer(routes(newView(cfg, "", false), nil, newHub(), "'self'"))
		defer srv.Close()
		res, err := http.Get(srv.URL + "/api/config")
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Version string }
		json.NewDecoder(res.Body).Decode(&v)
		res.Body.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/stream", nil)
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		want := "retry: 2000\n\nevent: config\ndata: " + v.Version + "\n\n"
		buf := make([]byte, len(want))
		if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != want {
			t.Fatalf("stream starts with %q (%v), want %q", buf, err, want)
		}
		return v.Version
	}
	cfg, err := LoadConfig("replaymap.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	a := version(cfg)
	if b := version(cfg); a == "" || a != b {
		t.Fatalf("version is not stable: %q, %q", a, b)
	}
	cfg.Nodes[0].Title += " (renamed)"
	if c := version(cfg); c == a {
		t.Fatalf("version did not change with the topology: %q", c)
	}
}

// External checks: any status below 500 means reachable; the first frames carry "no data".
func TestExternalProbe(t *testing.T) {
	status := http.StatusUnauthorized
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	deadAddr := dead.Listener.Addr().String()
	dead.Close()

	cfg, err := ParseConfig([]byte(`
tick: 200ms
nodes:
  - { id: app, kind: service, probe: { tcp: ["127.0.0.1:1"] }, needs: [api, cloud, plain] }
  - { id: api, kind: external, probe: { url: ["` + srv.URL + `/v1/"], every: 5s } }
  - { id: cloud, kind: external, probe: { url: ["` + srv.URL + `/"], tcp: ["` + deadAddr + `"] } }
  - { id: plain, kind: external }
`))
	if err != nil {
		t.Fatal(err)
	}
	if n := cfg.byID["cloud"]; n.Replicas != 2 || time.Duration(n.Probe.Every) != time.Minute {
		t.Fatalf("cloud: replicas %d, every %s", n.Replicas, time.Duration(n.Probe.Every))
	}
	c := NewCollector(cfg)
	now := time.Now()
	wait := func(want func(map[string]NodeState) bool) map[string]NodeState {
		t.Helper()
		var nodes map[string]NodeState
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if nodes, _ = c.Tick(context.Background(), now); want(nodes) {
				return nodes
			}
		}
		t.Fatalf("state did not settle: %+v", nodes)
		return nil
	}
	first, _ := c.Tick(context.Background(), now)
	if _, ok := first["plain"]; ok {
		t.Error("an external node without checks must have no state")
	}
	nodes := wait(func(n map[string]NodeState) bool {
		return !n["api"].Unknown && n["cloud"].Up == 1 && !n["cloud"].Unknown
	})
	if s := nodes["api"]; s.Up != 1 || s.Want != 1 {
		t.Errorf("api (401 is an answer): %+v", s)
	}
	if s := nodes["cloud"]; s.Up != 1 || s.Want != 2 {
		t.Errorf("cloud (one of two addresses refuses): %+v", s)
	}
	// Within the interval the address is not asked again.
	before := hits.Load()
	for i := 0; i < 20; i++ {
		c.Tick(context.Background(), now.Add(time.Duration(i)*200*time.Millisecond))
	}
	if hits.Load() != before {
		t.Errorf("checked again within the interval: %d → %d requests", before, hits.Load())
	}
	// After the interval the check repeats; a 5xx turns the node red.
	status = http.StatusBadGateway
	now = now.Add(6 * time.Second)
	if s := wait(func(n map[string]NodeState) bool { return n["api"].Up == 0 })["api"]; s.Unknown || s.Want != 1 {
		t.Errorf("api after 502: %+v", s)
	}
}

func TestExternalProbeConfig(t *testing.T) {
	for name, y := range map[string]string{
		"url on a service": `nodes: [{ id: a, kind: service, probe: { tcp: ["a:1"], url: ["https://x/"] } }]`,
		"http on external": `nodes: [{ id: a, kind: external, probe: { http: ["a:1/metrics"] } }]`,
		"not a URL":        `nodes: [{ id: a, kind: external, probe: { url: ["api.example.com"] } }]`,
		"every too short":  `nodes: [{ id: a, kind: external, probe: { url: ["https://x/"], every: 1s } }]`,
		"every alone":      `nodes: [{ id: a, kind: external, probe: { every: 30s } }]`,
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// A role follows its metric on every frame; an unlisted value shows no role.
func TestRole(t *testing.T) {
	replica := "0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "pg_replication_is_replica %s\npg_up 1\n", replica)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	cfg, err := ParseConfig([]byte(`
tick: 200ms
nodes:
  - { id: db, kind: store, probe: { tcp: ["` + addr + `"], scrape: ["` + addr + `/metrics"] } }
roles:
  - { metric: pg_replication_is_replica, on: [db], values: { "0": primary, "1": standby } }
`))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	now := time.Now()
	role := func() string {
		now = now.Add(200 * time.Millisecond)
		nodes, _ := c.Tick(context.Background(), now)
		return nodes["db"].Role
	}
	if got := role(); got != "primary" {
		t.Fatalf("role = %q, want primary", got)
	}
	replica = "1"
	if got := role(); got != "standby" {
		t.Fatalf("after failover role = %q, want standby", got)
	}
	replica = "7"
	role()
	now = now.Add(time.Second) // an unlisted value: the old role fades after the grace period
	if got := role(); got != "" {
		t.Fatalf("unlisted value: role = %q, want none", got)
	}
	for name, y := range map[string]string{
		"no values":   `nodes: [{ id: a, kind: store, probe: { tcp: ["a:1"], scrape: ["a:2/m"] } }]` + "\nroles: [{ metric: m, on: [a] }]",
		"not scraped": `nodes: [{ id: a, kind: store, probe: { tcp: ["a:1"] } }]` + "\nroles: [{ metric: m, on: [a], values: { \"0\": x } }]",
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// A tag with a space or a repeated tag is a config error.
func TestTags(t *testing.T) {
	cfg, err := ParseConfig([]byte(`nodes:
  - { id: db, kind: store, tags: [data, critical], probe: { tcp: ["db:5432"] } }
  - { id: api, kind: external, tags: [ext-api] }
  - { id: plain, kind: external }`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.byID["db"].Tags, ","); got != "data,critical" {
		t.Errorf("tags: %q", got)
	}
	for name, y := range map[string]string{
		"space in a tag": `nodes: [{ id: a, kind: external, tags: ["two words"] }]`,
		"repeated tag":   `nodes: [{ id: a, kind: external, tags: [x, x] }]`,
		"empty tag":      `nodes: [{ id: a, kind: external, tags: [""] }]`,
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// Metrics over HTTPS with a bearer token: the CA and the token come from files, a rotated token is picked up.
func TestScrapeAuthAndTLS(t *testing.T) {
	var token atomic.Value
	token.Store("s3cret")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token.Load().(string) || r.Header.Get("X-Scope-OrgID") != "team" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		fmt.Fprintln(w, "dep_total{dep=\"db\"} 1")
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca, tok := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	addr := strings.TrimPrefix(srv.URL, "https://")

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
auth:
  default: { bearer_token_file: %q, headers: { X-Scope-OrgID: team }, tls: { ca_file: %q } }
  untrusted: { bearer_token_file: %q, headers: { X-Scope-OrgID: team } }
nodes:
  - { id: app, kind: service, probe: { http: ["https://%s/metrics"] } }
  - { id: anon, kind: service, probe: { http: ["https://%s/metrics"], auth: none } }
  - { id: nocert, kind: service, probe: { http: ["https://%s/metrics"], auth: untrusted } }
  - { id: db, kind: external }
calls:
  - { metric: dep_total, to: $label.dep }
`, tok, ca, tok, addr, addr, addr)))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	now := time.Unix(1_800_000_000, 0)
	tick := func() map[string]NodeState {
		now = now.Add(time.Second)
		nodes, _ := c.Tick(context.Background(), now)
		return nodes
	}
	nodes := tick()
	if nodes["app"].Up != 1 {
		t.Fatalf("a node with the token and the CA must be up: %+v", nodes["app"])
	}
	if nodes["anon"].Up != 0 || nodes["nocert"].Up != 0 {
		t.Fatalf("no token or an unknown CA must not pass: anon %+v, nocert %+v", nodes["anon"], nodes["nocert"])
	}
	// The token is rotated: the old one is refused, the new file content is used at once.
	token.Store("next")
	tick()
	if nodes = tick(); nodes["app"].Up != 0 {
		t.Fatalf("the old token must be refused: %+v", nodes["app"])
	}
	os.WriteFile(tok, []byte("next"), 0o600)
	if nodes = tick(); nodes["app"].Up != 1 {
		t.Fatalf("the new token must be read from the file: %+v", nodes["app"])
	}
}

func TestAuthConfig(t *testing.T) {
	for name, y := range map[string]string{
		"unknown profile":  "nodes:\n  - { id: a, kind: service, probe: { http: ['a:1/metrics'], auth: nope } }",
		"auth on tcp only": "auth:\n  p: { bearer_token_file: /t }\nnodes:\n  - { id: a, kind: store, probe: { tcp: ['a:1'], auth: p } }",
		"token and basic":  "auth:\n  p: { bearer_token_file: /t, basic_auth: { username: u, password_file: /p } }",
		"cert without key": "auth:\n  p: { tls: { cert_file: /c } }",
		"reserved name":    "auth:\n  none: { bearer_token_file: /t }",
		"address":          "nodes:\n  - { id: a, kind: service, probe: { http: ['a/metrics'] } }",
		"tcp with a path":  "nodes:\n  - { id: a, kind: store, probe: { tcp: ['a:1/x'] } }",
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if tg, err := parseTarget("https://api.shop.svc:8443/metrics"); err != nil || !tg.https || tg.host != "api.shop.svc" || tg.port != "8443" || tg.path != "metrics" {
		t.Fatalf("parseTarget: %+v, %v", tg, err)
	}
}

// Prometheus as the source: one query per poll, calls spread over the frames until the next poll,
// replicas from "up", and "no data" rather than "offline" when Prometheus stops answering.
func TestPrometheusSource(t *testing.T) {
	var vec atomic.Value
	var fail atomic.Bool
	var queries atomic.Int32
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		r.ParseForm()
		q := r.Form.Get("query")
		if r.URL.Path != "/api/v1/query" || !strings.Contains(q, `namespace="shop"`) || !strings.Contains(q, "dep_total") || !strings.Contains(q, "up") {
			t.Errorf("unexpected query: %s %s", r.URL.Path, q)
		}
		queries.Add(1)
		var res []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(vec.Load().(string)), "\n") {
			for _, s := range parseSamples([]byte(line), map[string]bool{"up": true, "dep_total": true, "mesh_total": true, "pg_up": true, "lag": true}) {
				m := map[string]string{"__name__": s.name}
				for k, v := range s.labels {
					m[k] = v
				}
				res = append(res, map[string]any{"metric": m, "value": []any{1.0, fmt.Sprint(s.value)}})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": res}})
	}))
	defer prom.Close()

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
prometheus: { url: %q, every: 5s, selector: 'namespace="shop"' }
nodes:
  - { id: mobile, kind: external }
  - { id: api, kind: service, replicas: 2, probe: { prom: { job: api } } }
  - { id: db, kind: store, probe: { prom: { job: "pg-exporter" }, up_metric: pg_up } }
calls:
  - { metric: dep_total, to: $label.dep, fail: { result: error } }
  - { metric: mesh_total, from: $label.src, to: $label.dst }
gauges:
  - { metric: lag, on: [db], unit: s }
`, prom.URL)))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	c.promSync = true
	now := time.Unix(1_800_000_000, 0)
	tick := func() (map[string]NodeState, map[string]Edge) {
		now = now.Add(time.Second)
		nodes, edges := c.Tick(context.Background(), now)
		m := map[string]Edge{}
		for _, e := range edges {
			m[e.From+">"+e.To] = e
		}
		return nodes, m
	}

	vec.Store(`up{job="api",instance="a"} 1
up{job="api",instance="b"} 1
up{job="pg-exporter",instance="x"} 1
pg_up{job="pg-exporter",instance="x"} 1
lag{job="pg-exporter",instance="x"} 3
dep_total{job="api",instance="a",dep="db",result="ok"} 100
mesh_total{job="mesh",instance="m",src="mobile",dst="api"} 50`)
	nodes, edges := tick()
	if nodes["api"] != (NodeState{Up: 2, Want: 2}) || nodes["db"].Up != 1 || !nodes["db"].Has || nodes["db"].Val != 3 {
		t.Fatalf("states after the first poll: %+v", nodes)
	}
	if len(edges) != 0 {
		t.Fatalf("the first poll only remembers the counters: %+v", edges)
	}
	for i := 0; i < 4; i++ {
		if nodes, edges = tick(); len(edges) != 0 || nodes["api"].Up != 2 || !nodes["db"].Has {
			t.Fatalf("between polls the state holds and nothing is called: %+v %+v", nodes, edges)
		}
	}
	if queries.Load() != 2 {
		t.Fatalf("two polls per interval, got %d", queries.Load())
	}

	// Second poll: 10 calls and 5 failures over the interval, replica b and the database are down.
	vec.Store(`up{job="api",instance="a"} 1
up{job="api",instance="b"} 0
up{job="pg-exporter",instance="x"} 1
pg_up{job="pg-exporter",instance="x"} 0
dep_total{job="api",instance="a",dep="db",result="ok"} 110
dep_total{job="api",instance="a",dep="db",result="error"} 5
mesh_total{job="mesh",instance="m",src="mobile",dst="api"} 57`)
	var ok, bad, mesh int64
	busy := 0
	for i := 0; i < 9; i++ {
		nodes, edges = tick()
		if e, called := edges["api>db"]; called {
			busy++
			if e.OK != 2 || e.Fail != 1 {
				t.Fatalf("frame %d: calls must be spread evenly: %+v", i, edges)
			}
			if nodes["api"].Up != 1 || nodes["db"].Up != 0 || nodes["db"].Unknown {
				t.Fatalf("frame %d: api 1/2, db offline by pg_up: %+v", i, nodes)
			}
		}
		ok, bad, mesh = ok+edges["api>db"].OK, bad+edges["api>db"].Fail, mesh+edges["mobile>api"].OK
	}
	if ok != 10 || bad != 5 || mesh != 7 || busy != 5 {
		t.Fatalf("an interval of calls over five frames: ok %d, fail %d, mesh %d, frames %d", ok, bad, mesh, busy)
	}

	// Prometheus stops answering: after a poll interval and a half the nodes it decides have no data.
	fail.Store(true)
	for i := 0; i < 12; i++ {
		nodes, _ = tick()
	}
	if !nodes["api"].Unknown || !nodes["db"].Unknown {
		t.Fatalf("without Prometheus the state is unknown, not offline: %+v", nodes)
	}
}

func TestPrometheusConfig(t *testing.T) {
	for name, y := range map[string]string{
		"prom without source": "nodes:\n  - { id: a, kind: service, probe: { prom: { job: a } } }",
		"bad url":             "prometheus: { url: prometheus:9090 }",
		"mixed with http":     "prometheus: { url: 'http://p:9090' }\nnodes:\n  - { id: a, kind: service, probe: { prom: { job: a }, http: ['a:1/m'] } }",
		"external":            "prometheus: { url: 'http://p:9090' }\nnodes:\n  - { id: a, kind: external, probe: { prom: { job: a } } }",
		"up_metric alone":     "prometheus: { url: 'http://p:9090' }\nnodes:\n  - { id: a, kind: store, probe: { tcp: ['a:1'], up_metric: pg_up } }",
		"interval too short":  "prometheus: { url: 'http://p:9090', every: 100ms }",
		"braces in selector":  "prometheus: { url: 'http://p:9090', selector: '{a=\"b\"}' }",
	} {
		if _, err := ParseConfig([]byte(y)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// Discovery: a call end that matches no node becomes one, is placed next to its caller, survives a restart
// and makes open pages reload.
func TestDiscoverFromCalls(t *testing.T) {
	var body atomic.Value
	body.Store("")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body.Load()) }))
	defer app.Close()
	yml := fmt.Sprintf(`
discover: { limit: 3 }
nodes:
  - { id: app, kind: service, tier: 1, probe: { http: ["%s/metrics"] } }
calls:
  - { metric: http_total, from: $label.client }
  - { metric: dep_total, to: $label.dep, fail: { result: error } }
`, strings.TrimPrefix(app.URL, "http://"))
	cfg, err := ParseConfig([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := NewCollector(cfg)
	view := newView(cfg, "", false)
	hub := newHub()
	events, cancel := hub.Subscribe()
	defer cancel()
	keeper := &foundKeeper{dir: dir, keep: time.Hour}
	v0 := view.cur.Load().version
	now := time.Unix(1_800_000_000, 0)
	step := func(metrics string) map[string]Edge {
		body.Store(metrics)
		now = now.Add(time.Second)
		_, edges := c.Tick(context.Background(), now)
		keeper.step(cfg, view, hub, now)
		m := map[string]Edge{}
		for _, e := range edges {
			m[e.From+">"+e.To] = e
		}
		return m
	}
	step(`dep_total{dep="cache",result="ok"} 5`)
	edges := step(`dep_total{dep="cache",result="ok"} 7
dep_total{dep="queue",result="error"} 1
dep_total{dep="bad>id",result="ok"} 1
http_total{client="mobile"} 4`)
	if edges["app>cache"].OK != 2 || edges["app>queue"].Fail != 1 || edges["mobile>app"].OK != 4 || len(edges) != 3 {
		t.Fatalf("calls to discovered nodes: %+v", edges)
	}
	if n := cfg.byID["cache"]; n == nil || !n.found || n.Kind != "external" || n.Tier != 2 {
		t.Fatalf("cache must be discovered one column right of app: %+v", n)
	}
	if n := cfg.byID["mobile"]; n == nil || n.Tier != 0 {
		t.Fatalf("a caller of app must stand one column left of it: %+v", n)
	}
	if v := view.cur.Load(); v.version == v0 || !strings.Contains(string(v.json), `"id":"queue"`) || !strings.Contains(string(v.json), `"found":true`) {
		t.Fatalf("the page config must list the discovered nodes: %s", v.json)
	}
	select {
	case ev := <-events:
		if string(ev) != "event: config\ndata: "+view.cur.Load().version+"\n\n" {
			t.Fatalf("event: %q", ev)
		}
	default:
		t.Fatal("open pages must be told about the new config")
	}
	// The limit holds back a label with too many values.
	edges = step(`dep_total{dep="cache",result="ok"} 7
dep_total{dep="queue",result="error"} 1
dep_total{dep="one-more",result="ok"} 1
http_total{client="mobile"} 4`)
	if cfg.byID["one-more"] != nil || len(edges) != 0 {
		t.Fatalf("the fourth discovered node is over the limit: %+v", edges)
	}

	// A restart: the nodes come back from the file with their columns; a node nobody called for too long does not.
	if err := cfg.saveFound(dir, time.Hour, now); err != nil {
		t.Fatal(err)
	}
	again, _ := ParseConfig([]byte(yml))
	again.loadFound(dir, time.Hour, now)
	if n := again.byID["cache"]; n == nil || n.Tier != 2 || again.dirty {
		t.Fatalf("discovered nodes must survive a restart: %+v", n)
	}
	late, _ := ParseConfig([]byte(yml))
	late.loadFound(dir, time.Hour, now.Add(2*time.Hour))
	if len(late.found) != 0 {
		t.Fatalf("stale discovered nodes must be dropped: %d", len(late.found))
	}
	// Without the discover section nothing changes: an unknown value is dropped.
	plain, _ := ParseConfig([]byte(strings.Replace(yml, "discover: { limit: 3 }", "", 1)))
	if plain.discover("cache", now) {
		t.Fatal("discovery must be off by default")
	}
}

// A map from rules alone: Prometheus, no nodes in the config. A discovered node named like a job gets
// its replicas from the targets of that job.
func TestDiscoverWithPrometheus(t *testing.T) {
	var vec atomic.Value
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var res []map[string]any
		for _, s := range parseSamples([]byte(vec.Load().(string)), map[string]bool{"up": true, "mesh_total": true}) {
			m := map[string]string{"__name__": s.name}
			for k, v := range s.labels {
				m[k] = v
			}
			res = append(res, map[string]any{"metric": m, "value": []any{1.0, fmt.Sprint(s.value)}})
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"result": res}})
	}))
	defer prom.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
prometheus: { url: %q, every: 2s }
discover: { targets: job }
calls:
  - { metric: mesh_total, from: $label.src, to: $label.dst, fail: { code: "5.." } }
`, prom.URL)))
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(cfg)
	c.promSync = true
	now := time.Unix(1_800_000_000, 0)
	var nodes map[string]NodeState
	var edges []Edge
	poll := func(v string) {
		vec.Store(v)
		for i := 0; i < 2; i++ {
			now = now.Add(time.Second)
			nodes, edges = c.Tick(context.Background(), now)
		}
	}
	base := `up{job="api",instance="a"} 1
up{job="api",instance="b"} 0
up{job="kubelet",instance="k"} 1
`
	poll(base + `mesh_total{job="mesh",instance="m",src="web",dst="api",code="200"} 10`)
	poll(base + `mesh_total{job="mesh",instance="m",src="web",dst="api",code="200"} 14`)
	if len(edges) != 1 || edges[0].From != "web" || edges[0].To != "api" || edges[0].OK != 2 {
		t.Fatalf("calls between discovered nodes, spread over two frames: %+v", edges)
	}
	if cfg.byID["kubelet"] != nil {
		t.Fatal("a target that takes part in no call is not a node")
	}
	poll(base + `mesh_total{job="mesh",instance="m",src="web",dst="api",code="200"} 14`)
	if api := cfg.byID["api"]; api.Kind != "service" || nodes["api"] != (NodeState{Up: 1, Want: 2}) || api.Tier != 1 {
		t.Fatalf("api has targets in Prometheus: one of two up: %+v %+v", api, nodes["api"])
	}
	if _, ok := nodes["web"]; ok || cfg.byID["web"].Kind != "external" {
		t.Fatalf("web has no targets: a bare call end without a state: %+v", nodes)
	}
	// The targets are gone (the deployment was removed): the node is a bare call end again.
	poll(`up{job="kubelet",instance="k"} 1`)
	if api := cfg.byID["api"]; api.Kind != "external" {
		t.Fatalf("api without targets: %+v", api)
	}
}

// The page config carries the versions shown in the header.
func TestVersionsInPageConfig(t *testing.T) {
	t.Setenv("REPLAYMAP_CHART_VERSION", "1.2.3")
	cfg, _ := ParseConfig([]byte("nodes:\n  - { id: a, kind: external }"))
	var got struct{ App, Chart string }
	if err := json.Unmarshal(newView(cfg, "", false).cur.Load().json, &got); err != nil || got.App != buildVersion() || got.Chart != "1.2.3" {
		t.Fatalf("versions: %+v, %v", got, err)
	}
}

// Behind a proxy that passes a path prefix on: everything is served under it, /healthz also at the root.
func TestBasePath(t *testing.T) {
	cfg, _ := ParseConfig([]byte("nodes:\n  - { id: a, kind: external }"))
	srv := httptest.NewServer(under("replaymap/", routes(newView(cfg, "", false), nil, newHub(), "'self'")))
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for path, want := range map[string]int{
		"/replaymap/api/config": 200, "/replaymap/": 200, "/replaymap/app.js": 200, "/healthz": 200,
		"/replaymap": 307, "/": 302, "/api/config": 404, "/app.js": 404,
	} {
		res, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, res.StatusCode, want)
		}
	}
	if h := under("", http.NotFoundHandler()); fmt.Sprintf("%T", h) != "http.HandlerFunc" {
		t.Errorf("without a prefix the handler must be served as is: %T", h)
	}
}

// A changed config file is picked up without a restart; a broken one leaves the running config in place.
func TestConfigReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replaymap.yml")
	write := func(title, extra string) {
		os.WriteFile(path, []byte("title: "+title+"\ntick: 200ms\nnodes:\n  - { id: a, kind: external }\n"+extra), 0o644)
	}
	write("one", "")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := newHub()
	events, unsub := hub.Subscribe()
	defer unsub()
	view := newView(cfg, "", true)
	store, _ := OpenStore(t.TempDir(), time.Hour, time.Hour)
	source := func(c *Config) Source { return NewDemo(c) }
	reload, hup := make(chan *Config, 1), make(chan os.Signal, 1)
	go watchConfig(ctx, path, fileSum(path), 50*time.Millisecond, hup, reload)
	go run(ctx, cfg, source(cfg), store, hub, view, &foundKeeper{}, source, reload)

	title := func() string {
		var v struct{ Title string }
		json.Unmarshal(view.cur.Load().json, &v)
		return v.Title
	}
	waitEvent := func() bool {
		deadline := time.After(3 * time.Second)
		for {
			select {
			case b := <-events:
				if strings.HasPrefix(string(b), "event: config\n") {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}
	write("two", "  - { id: b, kind: external }\n")
	if !waitEvent() || title() != "two" || !strings.Contains(string(view.cur.Load().json), `"id":"b"`) {
		t.Fatalf("the new config must be served and announced, title %q", title())
	}
	write("three", "  - { id: b, kind: nonsense }\n")
	time.Sleep(300 * time.Millisecond)
	if title() != "two" {
		t.Fatalf("a broken config must not replace the running one, title %q", title())
	}
	write("four", "")
	if !waitEvent() || title() != "four" {
		t.Fatalf("a repaired config must be picked up, title %q", title())
	}
	// SIGHUP reloads even an unchanged file.
	hup <- syscall.SIGHUP
	if !waitEvent() {
		t.Fatal("SIGHUP must reload the config")
	}
}

// replaymap's own metrics and readiness: ready means frames are being built, and nothing else.
func TestOwnMetricsAndReadiness(t *testing.T) {
	old := stats
	defer func() { stats = old }()
	stats = &Stats{started: time.Now(), scrapes: map[string]*[2]int64{}}

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "x 1") }))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 500) }))
	defer bad.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
nodes:
  - { id: app, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: broken, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: maybe, kind: service, optional: true, probe: { tcp: ["127.0.0.1:1"] } }
  - { id: db, kind: external }
`, strings.TrimPrefix(good.URL, "http://"), strings.TrimPrefix(bad.URL, "http://"))))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, _ := OpenStore(dir, time.Hour, time.Hour)
	hub := newHub()
	view := newView(cfg, "", false)
	srv := httptest.NewServer(under("/map", routes(view, store, hub, "'self'")))
	defer srv.Close()
	get := func(path string) (int, string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	if code, _ := get("/readyz"); code != 503 {
		t.Fatalf("before the first frame /readyz must be 503, got %d", code)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Fatalf("/healthz is about the process only, got %d", code)
	}
	c := newCollector(cfg)
	now := time.Now()
	nodes, edges := c.Tick(context.Background(), now)
	stats.frame(cfg, nodes, now, 3*time.Millisecond)
	store.Append(now, nodes, edges)
	_, unsub := hub.Subscribe()
	defer unsub()

	for _, p := range []string{"/readyz", "/map/readyz"} {
		if code, _ := get(p); code != 200 {
			t.Fatalf("%s after a frame: %d", p, code)
		}
	}
	_, body := get("/metrics")
	for _, want := range []string{
		`replaymap_frames_total 1`,
		`replaymap_scrapes_total{node="app"} 1`,
		`replaymap_scrape_failures_total{node="app"} 0`,
		`replaymap_scrape_failures_total{node="broken"} 1`,
		`replaymap_scrape_failures_total{node="maybe"} 1`,
		`replaymap_node_up{node="app"} 1`,
		`replaymap_node_up{node="broken"} 0`,
		`replaymap_node_replicas_wanted{node="app"} 1`,
		`replaymap_nodes 4`,
		`replaymap_config_last_reload_successful 1`,
		`replaymap_history_write_errors_total 0`,
		`replaymap_stream_clients 1`,
		`replaymap_frame_interval_seconds 1`,
		"# TYPE replaymap_node_up gauge",
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	// A node whose state is not known and one that is not checked are absent rather than "down".
	for _, not := range []string{`replaymap_node_up{node="maybe"}`, `replaymap_node_up{node="db"}`, "replaymap_prometheus_"} {
		if strings.Contains(body, not) {
			t.Errorf("/metrics must not have %q", not)
		}
	}
	if !regexp.MustCompile(`(?m)^replaymap_history_bytes [1-9]`).MatchString(body) {
		t.Error("the history has a frame, its size must not be zero")
	}
	// Every line is either a comment or "name{labels} value".
	line := regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="[^"]*"\})? [-+0-9.e]+$`)
	for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
		if !strings.HasPrefix(l, "# ") && !line.MatchString(l) {
			t.Errorf("not a metric line: %q", l)
		}
	}

	// A config that does not apply, a disk that does not take frames — visible in the metrics, still ready.
	stats.reloadErr.Add(1)
	stats.reloadBad.Store(true)
	stats.writeErrs.Add(1)
	_, body = get("/metrics")
	if !strings.Contains(body, "replaymap_config_last_reload_successful 0\n") || !strings.Contains(body, "replaymap_history_write_errors_total 1\n") {
		t.Error("a failed reload and a failed write must show in the metrics")
	}
	if code, _ := get("/readyz"); code != 200 {
		t.Errorf("a failed reload or write must not make replaymap unready: %d", code)
	}
	// The loop stopped: not ready.
	stats.lastFrame.Store(time.Now().Add(-11 * time.Second).UnixMilli())
	if code, _ := get("/readyz"); code != 503 {
		t.Errorf("no frame for 11 s at a 1 s tick must be 503, got %d", code)
	}
	if stats.ready(10*time.Second, time.Now()) != true {
		t.Error("with a 10 s tick 11 s without a frame is still fine")
	}
	// After a reload the nodes of the old config are gone from the per-node series.
	stats.applied(time.Now())
	if _, body = get("/metrics"); strings.Contains(body, `node="app"`) || !strings.Contains(body, `replaymap_config_reloads_total{result="ok"} 1`) {
		t.Error("a reload must drop the per-node series and be counted")
	}
}

// A series that is missing from one answer and comes back is not a counter that started from zero:
// only what was added since counts. Both sources.
func TestSeriesMissingFromOneAnswer(t *testing.T) {
	sum := func(edges []Edge) (n int64) {
		for _, e := range edges {
			n += e.OK + e.Fail
		}
		return
	}
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, body.Load().(string)) }))
	defer srv.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
nodes:
  - { id: api, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: db, kind: external }
  - { id: cache, kind: external }
calls:
  - { metric: dep_total, to: $label.dep }
`, strings.TrimPrefix(srv.URL, "http://"))))
	if err != nil {
		t.Fatal(err)
	}
	c := newCollector(cfg)
	now := time.Unix(1_800_000_000, 0)
	step := func(v string, d time.Duration) int64 {
		body.Store(v)
		now = now.Add(d)
		_, e := c.Tick(context.Background(), now)
		return sum(e)
	}
	total := int64(0)
	for _, v := range []string{
		`dep_total{dep="db"} 100000`,
		`dep_total{dep="db"} 100003`,
		`other 1`, // the exporter answered without the series
		`dep_total{dep="db"} 100005`,
		"dep_total{dep=\"db\"} 100005\ndep_total{dep=\"cache\"} 2", // a series never seen before starts from zero
		`dep_total{dep="db"} 4`, // a restart: the counter began again
	} {
		total += step(v, time.Second)
	}
	if total != 5+2+4 {
		t.Fatalf("calls counted: %d, want 11", total)
	}
	// Gone for longer than seriesKeep with the replica alive: forgotten, so the map does not grow without end.
	step(`other 1`, time.Second)
	if n := len(c.reps["api"]); n != 1 {
		t.Fatalf("replicas: %d", n)
	}
	for _, rep := range c.reps["api"] {
		if len(rep.series) != 2 {
			t.Fatalf("both series must still be remembered, got %d", len(rep.series))
		}
	}
	// Answers keep coming, the series do not: after seriesKeep they are forgotten.
	for i := 0; i < 3; i++ {
		step(`other 1`, seriesKeep/2)
	}
	for _, rep := range c.reps["api"] {
		if len(rep.series) != 0 {
			t.Fatalf("series gone for over %s must be forgotten, %d left", seriesKeep, len(rep.series))
		}
	}

	// Prometheus as the source: the target is up, one of its series is missing from one poll.
	var vec atomic.Value
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var res []map[string]any
		for _, s := range parseSamples([]byte(vec.Load().(string)), map[string]bool{"up": true, "dep_total": true}) {
			m := map[string]string{"__name__": s.name}
			for k, v := range s.labels {
				m[k] = v
			}
			res = append(res, map[string]any{"metric": m, "value": []any{1.0, fmt.Sprint(s.value)}})
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"result": res}})
	}))
	defer prom.Close()
	pcfg, err := ParseConfig([]byte(fmt.Sprintf(`
prometheus: { url: %q, every: 2s }
nodes:
  - { id: api, kind: service, probe: { prom: { job: api } } }
  - { id: db, kind: external }
calls:
  - { metric: dep_total, to: $label.dep }
`, prom.URL)))
	if err != nil {
		t.Fatal(err)
	}
	pc := NewCollector(pcfg)
	pc.promSync = true
	total = 0
	const up = "up{job=\"api\",instance=\"a\"} 1\n"
	for _, v := range []string{
		up + `dep_total{job="api",instance="a",dep="db"} 100000`,
		up + `dep_total{job="api",instance="a",dep="db"} 100010`,
		up, // the series is stale for one poll
		up + `dep_total{job="api",instance="a",dep="db"} 100015`,
		up + `dep_total{job="api",instance="a",dep="db"} 100015`,
	} {
		vec.Store(v)
		for i := 0; i < 4; i++ {
			now = now.Add(time.Second)
			_, e := pc.Tick(context.Background(), now)
			total += sum(e)
		}
	}
	if total != 15 {
		t.Fatalf("Prometheus source, calls counted: %d, want 15", total)
	}
}

// The history file cannot be created: frames still carry the state, each of them whole, and writing
// resumes when the directory is back.
func TestFramesWithoutDisk(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	store, err := OpenStore(dir, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	fr, err := store.Append(now, map[string]NodeState{"a": {Up: 1, Want: 1}}, []Edge{{From: "a", To: "b", OK: 3}})
	if err == nil {
		t.Fatal("the directory is read-only, an error is expected")
	}
	if !fr.Key || fr.Nodes["a"].Up != 1 || len(fr.Edges) != 1 {
		t.Fatalf("the frame must be whole without the disk: %+v", fr)
	}
	// The next one too: nothing on the disk to catch a new page up, so every frame carries the state and the known links.
	fr, err = store.Append(now.Add(time.Second), map[string]NodeState{"a": {Up: 0, Want: 1}}, nil)
	if err == nil || !fr.Key || fr.Nodes["a"].Up != 0 || len(fr.Seen) != 1 {
		t.Fatalf("second frame without the disk: err=%v %+v", err, fr)
	}
	os.Chmod(dir, 0o700)
	fr, err = store.Append(now.Add(2*time.Second), map[string]NodeState{"a": {Up: 1, Want: 1}}, nil)
	if err != nil || !fr.Key {
		t.Fatalf("writing must resume with a key frame: err=%v key=%v", err, fr.Key)
	}
	frames, _ := store.Query(now.Add(-time.Minute).UnixMilli(), now.Add(time.Minute).UnixMilli(), 0, 1000)
	if len(frames) != 1 || frames[0].Nodes["a"].Up != 1 {
		t.Fatalf("history after the disk is back: %d frames", len(frames))
	}
}

// What a replica is: one instance, however many addresses and checks it has.
func TestReplicaCounting(t *testing.T) {
	if got := oneFamily([]string{"::1", "127.0.0.1", "fd00::2", "10.0.0.2"}); len(got) != 2 || got[0] != "127.0.0.1" || got[1] != "10.0.0.2" {
		t.Fatalf("a name with both families keeps IPv4: %v", got)
	}
	if got := oneFamily([]string{"fd00::1", "fd00::2"}); len(got) != 2 {
		t.Fatalf("IPv6 only stays as it is: %v", got)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "x 1") })
	web := httptest.NewServer(ok)
	defer web.Close()
	_, webPort, _ := net.SplitHostPort(strings.TrimPrefix(web.URL, "http://"))
	db, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := db.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, dbPort, _ := net.SplitHostPort(db.Addr().String())

	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
nodes:
  - { id: dual, kind: service, probe: { http: ["app.test:%[1]s/metrics"] } }
  - { id: both, kind: service, probe: { http: ["app.test:%[1]s/metrics"], tcp: ["APP.test:%[2]s"] } }
  - { id: two, kind: service, replicas: 2, probe: { http: ["app.test:%[1]s/metrics"], tcp: ["other.test:%[2]s"] } }
`, webPort, dbPort)))
	if err != nil {
		t.Fatal(err)
	}
	c := newCollector(cfg)
	// Every name has an IPv6 and an IPv4 address, as in a dual-stack cluster; nothing listens on the IPv6 one.
	c.lookup = func(context.Context, string) ([]string, error) { return []string{"::1", "127.0.0.1"}, nil }
	now := time.Unix(1_800_000_000, 0)
	tick := func() map[string]NodeState {
		now = now.Add(time.Second)
		nodes, _ := c.Tick(context.Background(), now)
		return nodes
	}
	old := stats
	defer func() { stats = old }()
	stats = &Stats{started: time.Now(), scrapes: map[string]*[2]int64{}}
	n := tick()
	if n["dual"].Up != 1 || n["both"].Up != 1 || n["two"].Up != 2 {
		t.Fatalf("dual-stack name: one replica; http+tcp on one host: one replica; on two hosts: two. Got %+v", n)
	}
	if s := stats.scrapes["dual"]; s[0] != 1 || s[1] != 0 {
		t.Fatalf("the IPv6 address of a dual-stack name must not be probed: %v", *s)
	}
	// The second check of the same host fails: the replica is not alive although its metrics answer.
	db.Close()
	for i := 0; i < 3; i++ {
		n = tick()
	}
	if n["dual"].Up != 1 || n["both"].Up != 0 || n["two"].Up != 1 {
		t.Fatalf("with the tcp port closed: dual 1, both 0, two 1. Got %+v", n)
	}
	// Long after: the replica whose second check fails is still known (its series are kept), not forgotten.
	for i := 0; i < 90; i++ {
		n = tick()
	}
	if len(c.reps["both"]) != 1 || n["both"].Up != 0 {
		t.Fatalf("a replica that answers over http stays known: %d, %+v", len(c.reps["both"]), n["both"])
	}
}

// Every reason a probe fails for gets a line in the log: a name that does not resolve, a refused connection,
// an answer that did not fit into the frame.
func TestProbeFailuresAreLogged(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log.SetOutput(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }))
	defer log.SetOutput(os.Stderr)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	closed, _ := net.Listen("tcp4", "127.0.0.1:0")
	refused := closed.Addr().String()
	closed.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf(`
tick: 300ms
nodes:
  - { id: noname, kind: service, probe: { http: ["nowhere.test:9090/metrics"] } }
  - { id: slow, kind: service, probe: { http: ["%s/metrics"] } }
  - { id: shut, kind: store, probe: { tcp: ["%s"] } }
`, strings.TrimPrefix(slow.URL, "http://"), refused)))
	if err != nil {
		t.Fatal(err)
	}
	c := newCollector(cfg)
	c.lookup = func(_ context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	for i := 0; i < 3; i++ { // the same reason is not repeated frame after frame
		c.Tick(context.Background(), time.Now())
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	for _, want := range []string{
		"noname nowhere.test:9090/metrics: lookup nowhere.test: no such host",
		"slow " + strings.TrimPrefix(slow.URL, "http://") + ": no answer within the frame",
		"shut " + refused + ": dial tcp " + refused + ": connect: connection refused",
	} {
		if strings.Count(out, want) != 1 {
			t.Errorf("the log must have exactly one line with %q:\n%s", want, out)
		}
	}
	// Shutting down is not a failure worth a line.
	buf.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	newCollector(cfg).Tick(ctx, time.Now())
	if strings.Contains(buf.String(), "slow ") || strings.Contains(buf.String(), "shut ") {
		t.Errorf("a cancelled frame must not log probe failures:\n%s", buf.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Durations take days, and a duration that does not parse is an error wherever it is written.
func TestDurations(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"168h": 168 * time.Hour, "30d": 30 * 24 * time.Hour, "1d12h": 36 * time.Hour, "0d": 0, "90m": 90 * time.Minute, "1.5h": 90 * time.Minute,
	} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Errorf("parseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "30", "d", "1.5d", "-1d", "1d-1h", "1dd", "30 d", "month", "99999d"} {
		if got, err := parseDuration(in); err == nil {
			t.Errorf("parseDuration(%q) = %v, an error is expected", in, got)
		}
	}
	// A variable: empty means the default, anything else is parsed or refused — never replaced silently.
	if d, err := durationOr("", time.Hour); err != nil || d != time.Hour {
		t.Fatalf("an unset variable: %v, %v", d, err)
	}
	if d, err := durationOr("30d", time.Hour); err != nil || d != 30*24*time.Hour {
		t.Fatalf("30d in a variable: %v, %v", d, err)
	}
	if d, err := durationOr("30days", time.Hour); err == nil {
		t.Fatalf("a variable that does not parse gave %v instead of an error", d)
	}
	var f Duration
	if err := f.Set("2d"); err != nil || time.Duration(f) != 48*time.Hour || f.String() != "48h0m0s" {
		t.Fatalf("flag value: %v, %v", f.String(), err)
	}
	cfg, err := ParseConfig([]byte("slow: 1d\nnodes:\n  - { id: a, kind: external }"))
	if err != nil || time.Duration(cfg.Slow) != 24*time.Hour {
		t.Fatalf("days in the config: %v", err)
	}
}

// Over plain HTTP too the target sees the name of the address in Host, not the IP it was dialled by.
func TestHostHeaderCarriesTheName(t *testing.T) {
	var host atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Store(r.Host)
		fmt.Fprintln(w, "m 1")
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	cfg, err := ParseConfig([]byte(fmt.Sprintf("nodes:\n  - { id: a, kind: service, probe: { http: ['web.shop.test:%s/metrics'] } }\ngauges:\n  - { metric: m, on: [a] }", port)))
	if err != nil {
		t.Fatal(err)
	}
	c := newCollector(cfg)
	c.lookup = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	nodes, _ := c.Tick(context.Background(), time.Now())
	if nodes["a"].Up != 1 {
		t.Fatalf("the node must be alive: %+v", nodes["a"])
	}
	if got, _ := host.Load().(string); got != "web.shop.test:"+port {
		t.Fatalf("Host = %q, want the name of the address", got)
	}
}

// A stream client that missed frames gets the state in full: at once when it connects, and instead of the
// next frame when it was too slow to take one.
func TestStreamCatchesUp(t *testing.T) {
	store, err := OpenStore(t.TempDir(), time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hub := newHub()
	cfg, _ := ParseConfig([]byte("nodes:\n  - { id: a, kind: external }"))
	if keyFrame(store) != nil {
		t.Fatal("no key frame before the first frame")
	}
	now := time.Now().Truncate(time.Hour).Add(10 * time.Minute) // away from the hour boundary, where a key frame is due anyway
	publish := func(at time.Time, nodes map[string]NodeState, edges []Edge) Frame {
		fr, err := store.Append(at, nodes, edges)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(fr)
		hub.Publish(b, func() []byte { return keyFrame(store) })
		return fr
	}
	decode := func(msg []byte) Frame {
		var fr Frame
		if err := json.Unmarshal(bytes.TrimPrefix(bytes.TrimSpace(msg), []byte("data: ")), &fr); err != nil {
			t.Fatalf("%q: %v", msg, err)
		}
		return fr
	}
	up, down := map[string]NodeState{"a": {Up: 1, Want: 1}, "b": {Up: 1, Want: 1}}, map[string]NodeState{"a": {Up: 0, Want: 1}, "b": {Up: 1, Want: 1}}
	publish(now, up, []Edge{{From: "a", To: "b", OK: 2}})

	slow, unsub := hub.Subscribe()
	defer unsub()
	// The client stops reading: its queue fills up and the frame in which the node goes down is not delivered.
	for i := 1; i <= cap(slow); i++ {
		publish(now.Add(time.Duration(i)*time.Second), up, nil)
	}
	lost := publish(now.Add(40*time.Second), down, nil)
	if lost.Key || lost.Nodes["a"].Up != 0 {
		t.Fatalf("the lost frame must be a regular one with the change: %+v", lost)
	}
	for len(slow) > 0 {
		<-slow
	}
	next := publish(now.Add(41*time.Second), down, []Edge{{From: "a", To: "b", OK: 1}})
	if next.Key || len(next.Nodes) != 0 {
		t.Fatalf("the frame after it carries no node changes: %+v", next)
	}
	got := decode(<-slow)
	if !got.Key || got.T != next.T || got.Nodes["a"].Up != 0 || got.Nodes["b"].Up != 1 || len(got.Seen) != 1 || len(got.Edges) != 1 {
		t.Fatalf("a client that missed a frame must get a key frame of the same moment: %+v", got)
	}
	// Back in step: regular frames again.
	publish(now.Add(42*time.Second), down, nil)
	if got := decode(<-slow); got.Key {
		t.Fatalf("after catching up the client gets regular frames: %+v", got)
	}

	// A page that connects (or reconnects) is told the state first.
	srv := httptest.NewServer(routes(newView(cfg, "", false), store, hub, "'self'"))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, 4096)
	var head []byte
	for !bytes.Contains(head, []byte("\n\ndata: ")) || !bytes.HasSuffix(head, []byte("\n\n")) {
		n, err := res.Body.Read(buf)
		if err != nil {
			t.Fatalf("stream: %v after %q", err, head)
		}
		head = append(head, buf[:n]...)
	}
	_, data, _ := bytes.Cut(head, []byte("\n\ndata: "))
	first := decode(data)
	if !first.Key || first.T != now.Add(42*time.Second).UnixMilli() || first.Nodes["a"].Up != 0 {
		t.Fatalf("the first message of a stream must be the current state: %+v", first)
	}
}
