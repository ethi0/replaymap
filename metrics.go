package main

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Stats are replaymap's own numbers, served on /metrics: is it producing frames, can it read its sources,
// is the history being written. Of the map itself only "is the node up" is exported.
type Stats struct {
	started time.Time

	frames    atomic.Int64
	lastFrame atomic.Int64 // unix ms; 0 = no frame yet
	frameNS   atomic.Int64 // time spent building frames
	writeErrs atomic.Int64

	promOK, promErr atomic.Int64
	promLast        atomic.Int64 // unix ms of the last query that succeeded

	reloadOK, reloadErr atomic.Int64
	reloadBad           atomic.Bool  // the file on disk is not the config that runs
	reloadAt            atomic.Int64 // unix ms of the last config applied
	dropped             atomic.Int64 // call ends not added because of the discover limit

	mu      sync.Mutex
	scrapes map[string]*[2]int64 // node → attempts, failures
	nodes   map[string]NodeState // last frame
	known   int
	found   int
	hasProm bool
}

var stats = &Stats{started: time.Now(), scrapes: map[string]*[2]int64{}}

// scrape counts one attempt to read a node's address.
func (s *Stats) scrape(node string, ok bool) {
	s.mu.Lock()
	c := s.scrapes[node]
	if c == nil {
		c = &[2]int64{}
		s.scrapes[node] = c
	}
	c[0]++
	if !ok {
		c[1]++
	}
	s.mu.Unlock()
}

// frame records a frame that has been built.
func (s *Stats) frame(cfg *Config, nodes map[string]NodeState, now time.Time, took time.Duration) {
	s.frames.Add(1)
	s.frameNS.Add(int64(took))
	s.lastFrame.Store(now.UnixMilli())
	s.mu.Lock()
	s.nodes, s.known, s.found, s.hasProm = nodes, len(cfg.Nodes)+len(cfg.found), len(cfg.found), cfg.Prometheus != nil
	s.mu.Unlock()
}

// applied records a config put in place; nodes that are gone must not linger in the per-node series.
func (s *Stats) applied(now time.Time) {
	s.reloadOK.Add(1)
	s.reloadBad.Store(false)
	s.reloadAt.Store(now.UnixMilli())
	s.mu.Lock()
	s.scrapes, s.nodes = map[string]*[2]int64{}, nil
	s.mu.Unlock()
}

// ready tells whether the main loop is producing frames: the last one is not older than a few ticks.
// Sources and the disk are deliberately not part of it — the map must stay reachable when they fail.
func (s *Stats) ready(tick time.Duration, now time.Time) bool {
	last := s.lastFrame.Load()
	return last != 0 && now.Sub(time.UnixMilli(last)) <= max(5*tick, 10*time.Second)
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// write renders the numbers in the Prometheus text format.
func (s *Stats) write(w *strings.Builder, tick time.Duration, store *Store, hub *Hub) {
	metric := func(name, kind, help string) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	}
	one := func(name, kind, help string, v float64) {
		metric(name, kind, help)
		fmt.Fprintf(w, "%s %g\n", name, v)
	}
	sec := func(ms int64) float64 { return float64(ms) / 1000 }

	metric("replaymap_build_info", "gauge", "Version of replaymap.")
	fmt.Fprintf(w, "replaymap_build_info{version=\"%s\"} 1\n", labelEscaper.Replace(buildVersion()))
	one("process_start_time_seconds", "gauge", "Start time of the process.", sec(s.started.UnixMilli()))

	one("replaymap_frames_total", "counter", "Frames built.", float64(s.frames.Load()))
	one("replaymap_frame_interval_seconds", "gauge", "Configured frame length (tick).", tick.Seconds())
	one("replaymap_last_frame_timestamp_seconds", "gauge", "Time of the last frame; 0 before the first one.", sec(s.lastFrame.Load()))
	one("replaymap_frame_build_seconds_total", "counter", "Time spent building frames: polling the sources and counting.", time.Duration(s.frameNS.Load()).Seconds())

	s.mu.Lock()
	ids := make([]string, 0, len(s.scrapes))
	for id := range s.scrapes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	metric("replaymap_scrapes_total", "counter", "Attempts to read a node's address directly (metrics or a TCP check).")
	for _, id := range ids {
		fmt.Fprintf(w, "replaymap_scrapes_total{node=\"%s\"} %d\n", labelEscaper.Replace(id), s.scrapes[id][0])
	}
	metric("replaymap_scrape_failures_total", "counter", "Attempts that failed: no answer, an error status, the name does not resolve.")
	for _, id := range ids {
		fmt.Fprintf(w, "replaymap_scrape_failures_total{node=\"%s\"} %d\n", labelEscaper.Replace(id), s.scrapes[id][1])
	}
	ids = ids[:0]
	for id, st := range s.nodes {
		if !st.Unknown {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	metric("replaymap_node_up", "gauge", "1 when at least one replica of the node answers, 0 when none does. Absent while the state is not known.")
	for _, id := range ids {
		up := 0
		if s.nodes[id].Up > 0 {
			up = 1
		}
		fmt.Fprintf(w, "replaymap_node_up{node=\"%s\"} %d\n", labelEscaper.Replace(id), up)
	}
	metric("replaymap_node_replicas_up", "gauge", "Replicas of the node that answer.")
	for _, id := range ids {
		fmt.Fprintf(w, "replaymap_node_replicas_up{node=\"%s\"} %d\n", labelEscaper.Replace(id), s.nodes[id].Up)
	}
	metric("replaymap_node_replicas_wanted", "gauge", "Replicas the node is expected to have.")
	for _, id := range ids {
		fmt.Fprintf(w, "replaymap_node_replicas_wanted{node=\"%s\"} %d\n", labelEscaper.Replace(id), s.nodes[id].Want)
	}
	known, found, hasProm := s.known, s.found, s.hasProm
	s.mu.Unlock()

	one("replaymap_nodes", "gauge", "Nodes on the map, discovered ones included.", float64(known))
	one("replaymap_discovered_nodes", "gauge", "Nodes found from calls rather than written in the config.", float64(found))
	one("replaymap_discover_dropped_total", "counter", "Call ends not added because the discover limit was reached.", float64(s.dropped.Load()))

	if hasProm {
		metric("replaymap_prometheus_queries_total", "counter", "Queries to the Prometheus API by result.")
		fmt.Fprintf(w, "replaymap_prometheus_queries_total{result=\"ok\"} %d\n", s.promOK.Load())
		fmt.Fprintf(w, "replaymap_prometheus_queries_total{result=\"error\"} %d\n", s.promErr.Load())
		one("replaymap_prometheus_last_success_timestamp_seconds", "gauge", "Time of the last query that succeeded; 0 if none has.", sec(s.promLast.Load()))
	}

	metric("replaymap_config_reloads_total", "counter", "Config reloads by result.")
	fmt.Fprintf(w, "replaymap_config_reloads_total{result=\"ok\"} %d\n", s.reloadOK.Load())
	fmt.Fprintf(w, "replaymap_config_reloads_total{result=\"error\"} %d\n", s.reloadErr.Load())
	bad := 1.0
	if s.reloadBad.Load() {
		bad = 0
	}
	one("replaymap_config_last_reload_successful", "gauge", "0 when the config file has changed and could not be applied: the previous config still runs.", bad)
	one("replaymap_config_last_reload_success_timestamp_seconds", "gauge", "Time the running config was applied.", sec(s.reloadAt.Load()))

	one("replaymap_history_write_errors_total", "counter", "Frames that could not be written to the disk.", float64(s.writeErrs.Load()))
	if store != nil {
		size, oldest := store.usage()
		one("replaymap_history_bytes", "gauge", "Size of the history on the disk.", float64(size))
		one("replaymap_history_oldest_timestamp_seconds", "gauge", "Start of the oldest hour kept; 0 when there is no history.", sec(oldest))
	}
	if hub != nil {
		hub.mu.Lock()
		n := len(hub.subs)
		hub.mu.Unlock()
		one("replaymap_stream_clients", "gauge", "Open pages: connections to the live stream.", float64(n))
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	one("go_goroutines", "gauge", "Goroutines.", float64(runtime.NumGoroutine()))
	one("go_memstats_heap_alloc_bytes", "gauge", "Heap bytes in use.", float64(m.HeapAlloc))
	one("go_memstats_sys_bytes", "gauge", "Bytes obtained from the system.", float64(m.Sys))
}

// selfRoutes adds /metrics and /readyz.
func selfRoutes(mux *http.ServeMux, v *View, store *Store, hub *Hub) {
	tick := func() time.Duration { return time.Duration(v.tick.Load()) * time.Millisecond }
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		stats.write(&b, tick(), store, hub)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Write([]byte(b.String()))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !stats.ready(tick(), time.Now()) {
			http.Error(w, "no fresh frame: the main loop is not producing frames", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
}

// usage is the size of the history on the disk and the start of its oldest hour, unix ms.
func (s *Store) usage() (size, oldest int64) {
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".gz"), ".jsonl")
		t, err := time.Parse(segLayout, name)
		if err != nil || name == e.Name() {
			continue
		}
		if info, err := e.Info(); err == nil {
			size += info.Size()
		}
		if ms := t.UnixMilli(); oldest == 0 || ms < oldest {
			oldest = ms
		}
	}
	return
}
