// replaymap is a live map of calls between services and stores.
package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// version is set at build time (-ldflags "-X main.version=..."); go install fills it from the module version.
var version = "dev"

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envDur reads a duration from a variable. A value that does not parse stops the start: falling back to the
// default would keep a week of history for someone who asked for a month.
func envDur(key string, def time.Duration) Duration {
	d, err := durationOr(os.Getenv(key), def)
	if err != nil {
		log.Fatalf("%s: %v", key, err)
	}
	return Duration(d)
}

func durationOr(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	return parseDuration(s)
}

func main() {
	var (
		cfgPath   = flag.String("config", env("REPLAYMAP_CONFIG", "replaymap.yml"), "topology and rules")
		listen    = flag.String("listen", env("REPLAYMAP_LISTEN", ":9120"), "HTTP listen address")
		dataDir   = flag.String("data", env("REPLAYMAP_DATA", "data"), "history directory")
		keep      = envDur("REPLAYMAP_RETENTION", 7*24*time.Hour)
		quiet     = envDur("REPLAYMAP_FORGET", 24*time.Hour)
		grafana   = flag.String("grafana-url", env("REPLAYMAP_GRAFANA_URL", ""), "Grafana link in the header")
		ancestors = flag.String("frame-ancestors", env("REPLAYMAP_FRAME_ANCESTORS", "'self'"), "who may embed the page in an iframe (CSP frame-ancestors)")
		demo      = flag.Bool("demo", env("REPLAYMAP_DEMO", "") != "", "made-up traffic instead of probes")
		basePath  = flag.String("base-path", env("REPLAYMAP_BASE_PATH", ""), "path prefix the page is served under, e.g. /replaymap")
	)
	flag.Var(&keep, "retention", "how long to keep history")
	flag.Var(&quiet, "forget", "silence after which an edge disappears from the graph")
	retention, forget := (*time.Duration)(&keep), (*time.Duration)(&quiet)
	check := flag.Bool("check", false, "validate the config and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("replaymap", buildVersion())
		return
	}

	loaded := fileSum(*cfgPath)
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config %s: %v", *cfgPath, err)
	}
	if *check {
		fmt.Printf("%s: ok, %d nodes, %d rules\n", *cfgPath, len(cfg.Nodes), len(cfg.Calls))
		return
	}
	if *demo {
		*dataDir = filepath.Join(*dataDir, "demo") // keep made-up frames out of the real history
	}
	store, err := OpenStore(*dataDir, *retention, *forget)
	if err != nil {
		log.Fatalf("history: %v", err)
	}
	// source builds what produces frames for a config; called again when the config is reloaded.
	source := func(cfg *Config) Source {
		if *demo {
			return NewDemo(cfg)
		}
		cfg.loadFound(*dataDir, *retention, time.Now())
		return NewCollector(cfg)
	}
	src := source(cfg)
	hub := newHub()
	view := newView(cfg, *grafana, *demo)
	found := &foundKeeper{dir: *dataDir, keep: *retention}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reload := make(chan *Config, 1)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	stats.reloadAt.Store(time.Now().UnixMilli())
	go watchConfig(ctx, *cfgPath, loaded, 5*time.Second, hup, reload)
	go run(ctx, cfg, src, store, hub, view, found, source, reload)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           under(*basePath, routes(view, store, hub, *ancestors)),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Printf("replaymap %s listening on %s: %d nodes, frame %s, history %s in %s", buildVersion(), *listen, len(cfg.Nodes), time.Duration(cfg.Tick), *retention, *dataDir)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// foundKeeper rebuilds the page and saves discovered nodes when they change, not more often than every few
// seconds: nodes tend to appear in bursts.
type foundKeeper struct {
	dir     string
	keep    time.Duration
	rebuilt time.Time
	saved   time.Time
}

func (k *foundKeeper) step(cfg *Config, view *View, hub *Hub, now time.Time) {
	if cfg.Discover == nil {
		return
	}
	// Once in a while even without changes: "last seen" moves on and old nodes expire.
	if (cfg.dirty && now.Sub(k.rebuilt) >= 5*time.Second) || now.Sub(k.saved) >= 10*time.Minute {
		changed := cfg.dirty
		cfg.dirty = false
		if err := cfg.saveFound(k.dir, k.keep, now); err != nil {
			log.Print(err)
		}
		k.saved = now
		if changed || cfg.dirty {
			cfg.dirty = false
			k.rebuilt = now
			hub.Event("config", view.rebuild())
		}
	}
}

// fileSum is the fingerprint of the config file as it was loaded.
func fileSum(path string) [32]byte {
	raw, _ := os.ReadFile(path)
	return sha256.Sum256(raw)
}

// watchConfig notices that the config file has changed — on SIGHUP at once, otherwise by looking at it every
// few seconds, which also covers a Kubernetes ConfigMap — and hands over the new config. A file that does not
// parse is reported and the running config stays.
func watchConfig(ctx context.Context, path string, last [32]byte, every time.Duration, hup <-chan os.Signal, out chan *Config) {
	sum := func() (raw []byte, h [32]byte, err error) {
		if raw, err = os.ReadFile(path); err == nil {
			h = sha256.Sum256(raw)
		}
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		forced := false
		select {
		case <-ctx.Done():
			return
		case <-hup:
			forced = true
		case <-t.C:
		}
		raw, h, err := sum()
		if err != nil || (h == last && !forced) {
			continue
		}
		last = h
		cfg, err := ParseConfig(raw)
		if err != nil {
			log.Printf("config %s changed but is not valid, the running one stays: %v", path, err)
			stats.reloadErr.Add(1)
			stats.reloadBad.Store(true)
			continue
		}
		select { // only the newest matters
		case <-out:
		default:
		}
		out <- cfg
	}
}

// under serves h below a path prefix, for a proxy that passes the prefix on. /healthz, /readyz and /metrics
// also stay at the root.
func under(base string, h http.Handler) http.Handler {
	base = "/" + strings.Trim(base, "/")
	if base == "/" {
		return h
	}
	mux := http.NewServeMux()
	mux.Handle(base+"/", http.StripPrefix(base, h))
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} { // what probes and Prometheus ask for
		mux.Handle("GET "+p, h)
	}
	mux.Handle("GET /{$}", http.RedirectHandler(base+"/", http.StatusFound))
	return mux
}

// run is the main loop: one frame per tick.
func run(ctx context.Context, cfg *Config, src Source, store *Store, hub *Hub, view *View, found *foundKeeper, source func(*Config) Source, reload <-chan *Config) {
	t := time.NewTicker(time.Duration(cfg.Tick))
	defer t.Stop()
	var (
		writeErr   string // the last history write error, logged once a minute while it lasts
		writeErrAt time.Time
	)
	for {
		select {
		case <-ctx.Done():
			return
		case next := <-reload:
			// A new config: what was discovered under the old one is saved for the new one to pick up;
			// counters are read afresh, so the first frame carries states only.
			if cfg.Discover != nil {
				if err := cfg.saveFound(found.dir, found.keep, time.Now()); err != nil {
					log.Print(err)
				}
			}
			cfg, src = next, source(next)
			stats.applied(time.Now())
			t.Reset(time.Duration(cfg.Tick))
			hub.Event("config", view.swap(cfg))
			log.Printf("config reloaded: %d nodes, %d rules, frame %s", len(cfg.Nodes), len(cfg.Calls), time.Duration(cfg.Tick))
		case now := <-t.C:
			nodes, edges := src.Tick(ctx, now)
			stats.frame(cfg, nodes, now, time.Since(now))
			found.step(cfg, view, hub, now)
			fr, err := store.Append(now, nodes, edges)
			if err != nil { // the live stream works without the disk
				stats.writeErrs.Add(1)
				if msg := err.Error(); msg != writeErr || now.Sub(writeErrAt) >= time.Minute {
					writeErr, writeErrAt = msg, now
					log.Printf("write frame: %v", err)
				}
			}
			if b, err := json.Marshal(fr); err == nil {
				hub.Publish(b, func() []byte { return keyFrame(store) })
			}
		}
	}
}

// keyFrame is the current state as a key frame in JSON; nil before the first frame.
func keyFrame(store *Store) []byte {
	if store == nil {
		return nil
	}
	fr, ok := store.Key()
	if !ok {
		return nil
	}
	b, _ := json.Marshal(fr)
	return b
}

// Hub fans frames out to the open SSE connections.
type Hub struct {
	mu   sync.Mutex
	subs map[chan []byte]bool // true: the client missed a message and needs a key frame next
}

func newHub() *Hub { return &Hub{subs: map[chan []byte]bool{}} }

func message(frame []byte) []byte { return append(append([]byte("data: "), frame...), '\n', '\n') }

// Publish sends a frame. A client that missed a message gets the frame key() returns instead — the same moment
// with the full state — because the changes it missed are in no later regular frame.
func (h *Hub) Publish(frame []byte, key func() []byte) {
	msg := message(frame)
	var full []byte
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch, behind := range h.subs {
		b := msg
		if behind {
			if full == nil {
				if full = msg; key != nil {
					if k := key(); k != nil {
						full = message(k)
					}
				}
			}
			b = full
		}
		select {
		case ch <- b:
			h.subs[ch] = false
		default:
			h.subs[ch] = true
		}
	}
}

// Event sends a named event (a new config version).
func (h *Hub) Event(name, data string) {
	b := []byte("event: " + name + "\ndata: " + data + "\n\n")
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- b:
		default:
			h.subs[ch] = true
		}
	}
}

func (h *Hub) Subscribe() (chan []byte, func()) {
	ch := make(chan []byte, 32)
	h.mu.Lock()
	h.subs[ch] = false
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// View is what the page is built from: the nodes and the settings, as JSON with a version.
// It is rebuilt when nodes are discovered; an open page reloads itself when the version differs.
type View struct {
	cfg     *Config
	grafana string
	demo    bool
	app     string // version of replaymap, shown in the page header
	chart   string // version of the Helm chart it was installed with, when the chart says so
	static  fs.FS
	files   []byte       // hash of the UI files
	tick    atomic.Int64 // frame length, ms
	cur     atomic.Pointer[viewData]
}

type viewData struct {
	json    []byte
	version string
}

func newView(cfg *Config, grafana string, demo bool) *View {
	v := &View{cfg: cfg, grafana: grafana, demo: demo, app: buildVersion(), chart: os.Getenv("REPLAYMAP_CHART_VERSION")}
	v.static, _ = fs.Sub(webFS, "web")
	sum := sha256.New()
	fs.WalkDir(v.static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(v.static, p)
			sum.Write([]byte(p))
			sum.Write(b)
		}
		return nil
	})
	v.files = sum.Sum(nil)
	v.rebuild()
	return v
}

// swap puts a reloaded config in place.
func (v *View) swap(cfg *Config) string {
	v.cfg = cfg
	return v.rebuild()
}

// rebuild must run where the config is not being changed: at startup or in the main loop.
func (v *View) rebuild() string {
	cfg := v.cfg
	v.tick.Store(time.Duration(cfg.Tick).Milliseconds())
	type nodeView struct {
		ID       string   `json:"id"`
		Title    string   `json:"title"`
		Note     string   `json:"note,omitempty"`
		Kind     string   `json:"kind"`
		Group    string   `json:"group,omitempty"`
		Tags     []string `json:"tags,omitempty"`
		Tier     int      `json:"tier"`
		Replicas int      `json:"replicas"`
		Needs    []string `json:"needs,omitempty"`
		Relay    string   `json:"relay,omitempty"`
		SlowUS   int64    `json:"slow_us,omitempty"`
		Probed   bool     `json:"probed,omitempty"`   // external node with reachability checks
		HasRole  bool     `json:"has_role,omitempty"` // the node shows a role read from a metric
		Gauge    *struct {
			Name string  `json:"name"`
			Unit string  `json:"unit,omitempty"`
			Warn float64 `json:"warn,omitempty"`
		} `json:"gauge,omitempty"`
		Found bool `json:"found,omitempty"` // discovered from calls, not written in the config
	}
	view := struct {
		Title   string     `json:"title,omitempty"`
		Lang    string     `json:"lang,omitempty"`
		TickMS  int64      `json:"tick_ms"`
		Fade    int        `json:"fade"`
		Grafana string     `json:"grafana_url,omitempty"`
		Demo    bool       `json:"demo,omitempty"`
		App     string     `json:"app"`
		Chart   string     `json:"chart,omitempty"`
		Nodes   []nodeView `json:"nodes"`
		Version string     `json:"version"`
	}{App: v.app, Chart: v.chart, Title: cfg.Title, Lang: cfg.Lang, TickMS: time.Duration(cfg.Tick).Milliseconds(), Fade: cfg.Fade, Grafana: v.grafana, Demo: v.demo, Nodes: []nodeView{}}
	for _, n := range cfg.all() {
		nv := nodeView{n.ID, n.Title, n.Note, n.Kind, n.Group, n.Tags, n.Tier, n.Replicas, n.Needs, n.Relay, cfg.slowUS(n), n.probed(), n.role != nil, nil, n.found}
		if g := n.gauge; g != nil {
			nv.Gauge = &struct {
				Name string  `json:"name"`
				Unit string  `json:"unit,omitempty"`
				Warn float64 `json:"warn,omitempty"`
			}{g.Name, g.Unit, g.Warn}
		}
		view.Nodes = append(view.Nodes, nv)
	}
	// Version of the topology and the UI files.
	sum := sha256.New()
	json.NewEncoder(sum).Encode(view)
	sum.Write(v.files)
	view.Version = hex.EncodeToString(sum.Sum(nil))[:16]
	b, _ := json.Marshal(view)
	v.cur.Store(&viewData{b, view.Version})
	return view.Version
}

func routes(v *View, store *Store, hub *Hub, ancestors string) http.Handler {
	static := v.static

	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	selfRoutes(mux, v, store, hub)
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(v.cur.Load().json)
	})
	mux.HandleFunc("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		to, _ := strconv.ParseInt(q.Get("to"), 10, 64)
		from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
		step, _ := strconv.ParseInt(q.Get("step"), 10, 64)
		if to <= 0 {
			to = time.Now().UnixMilli()
		}
		if from <= 0 || from >= to {
			from = to - 10*time.Minute.Milliseconds()
		}
		tickMS := v.tick.Load()
		frames, used := store.Query(from, to, max(step, 0), tickMS)
		if used == 0 {
			used = tickMS
		}
		if frames == nil {
			frames = []Frame{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"step_ms": used, "frames": frames})
	})
	mux.HandleFunc("GET /api/stream", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming is not supported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		ch, cancel := hub.Subscribe()
		defer cancel()
		w.Write([]byte("retry: 2000\n\nevent: config\ndata: " + v.cur.Load().version + "\n\n"))
		// The state as it is now, taken after subscribing so that no frame falls in between: a page that
		// reconnects has missed frames, and the node changes in them are in no later regular frame.
		if k := keyFrame(store); k != nil {
			w.Write(message(k))
		}
		fl.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case b := <-ch:
				w.Write(b)
				fl.Flush()
			}
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only explicitly allowed origins may show the page in an iframe.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors "+ancestors)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}
