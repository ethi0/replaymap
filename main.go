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
	"sync"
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

func envDur(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return d
	}
	return def
}

func main() {
	var (
		cfgPath   = flag.String("config", env("REPLAYMAP_CONFIG", "replaymap.yml"), "topology and rules")
		listen    = flag.String("listen", env("REPLAYMAP_LISTEN", ":9120"), "HTTP listen address")
		dataDir   = flag.String("data", env("REPLAYMAP_DATA", "data"), "history directory")
		retention = flag.Duration("retention", envDur("REPLAYMAP_RETENTION", 7*24*time.Hour), "how long to keep history")
		forget    = flag.Duration("forget", envDur("REPLAYMAP_FORGET", 24*time.Hour), "silence after which an edge disappears from the graph")
		grafana   = flag.String("grafana-url", env("REPLAYMAP_GRAFANA_URL", ""), "Grafana link in the header")
		ancestors = flag.String("frame-ancestors", env("REPLAYMAP_FRAME_ANCESTORS", "'self'"), "who may embed the page in an iframe (CSP frame-ancestors)")
		demo      = flag.Bool("demo", env("REPLAYMAP_DEMO", "") != "", "made-up traffic instead of probes")
	)
	check := flag.Bool("check", false, "validate the config and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("replaymap", buildVersion())
		return
	}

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
	var src Source = NewCollector(cfg)
	if *demo {
		src = NewDemo(cfg)
	}
	hub := &Hub{subs: map[chan []byte]struct{}{}}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go run(ctx, cfg, src, store, hub)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           routes(cfg, store, hub, *grafana, *ancestors, *demo),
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

// run is the main loop: one frame per tick.
func run(ctx context.Context, cfg *Config, src Source, store *Store, hub *Hub) {
	t := time.NewTicker(time.Duration(cfg.Tick))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			nodes, edges := src.Tick(ctx, now)
			fr, err := store.Append(now, nodes, edges)
			if err != nil {
				log.Printf("write frame: %v", err) // the live stream works without the disk
			}
			if b, err := json.Marshal(fr); err == nil {
				hub.Publish(b)
			}
		}
	}
}

// Hub fans frames out to the open SSE connections.
type Hub struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

func (h *Hub) Publish(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- b:
		default: // a slow client skips a frame; the next key frame catches it up
		}
	}
}

func (h *Hub) Subscribe() (chan []byte, func()) {
	ch := make(chan []byte, 32)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func routes(cfg *Config, store *Store, hub *Hub, grafana, ancestors string, demo bool) http.Handler {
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
	}
	view := struct {
		Title   string     `json:"title,omitempty"`
		Lang    string     `json:"lang,omitempty"`
		TickMS  int64      `json:"tick_ms"`
		Fade    int        `json:"fade"`
		Grafana string     `json:"grafana_url,omitempty"`
		Demo    bool       `json:"demo,omitempty"`
		Nodes   []nodeView `json:"nodes"`
		Version string     `json:"version"`
	}{Title: cfg.Title, Lang: cfg.Lang, TickMS: time.Duration(cfg.Tick).Milliseconds(), Fade: cfg.Fade, Grafana: grafana, Demo: demo}
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		v := nodeView{n.ID, n.Title, n.Note, n.Kind, n.Group, n.Tags, n.Tier, n.Replicas, n.Needs, n.Relay, cfg.slowUS(n), n.probed(), n.role != nil, nil}
		if g := n.gauge; g != nil {
			v.Gauge = &struct {
				Name string  `json:"name"`
				Unit string  `json:"unit,omitempty"`
				Warn float64 `json:"warn,omitempty"`
			}{g.Name, g.Unit, g.Warn}
		}
		view.Nodes = append(view.Nodes, v)
	}
	static, _ := fs.Sub(webFS, "web")
	// Version of the topology and the UI files: an open page reloads itself when it differs.
	sum := sha256.New()
	json.NewEncoder(sum).Encode(view)
	fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(static, p)
			sum.Write([]byte(p))
			sum.Write(b)
		}
		return nil
	})
	view.Version = hex.EncodeToString(sum.Sum(nil))[:16]
	cfgJSON, _ := json.Marshal(view)

	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(cfgJSON)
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
		frames, used := store.Query(from, to, max(step, 0), view.TickMS)
		if used == 0 {
			used = view.TickMS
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
		w.Write([]byte("retry: 2000\n\nevent: config\ndata: " + view.Version + "\n\n"))
		fl.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case b := <-ch:
				w.Write([]byte("data: "))
				w.Write(b)
				w.Write([]byte("\n\n"))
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
