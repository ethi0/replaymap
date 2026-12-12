package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NodeState is a node's state in one frame: replicas up out of the expected number.
type NodeState struct {
	Up      int  `json:"u"`
	Want    int  `json:"w"`
	Unknown bool `json:"x,omitempty"` // optional node that has not answered yet

	// Gauge value; Has tells "no value" from zero.
	Has bool    `json:"h,omitempty"`
	Val float64 `json:"v,omitempty"`

	// Current role, e.g. "primary"; empty = unknown.
	Role string `json:"r,omitempty"`
}

// worse merges two states of a node: fewer replicas up, highest gauge value.
func worse(a, b NodeState) NodeState {
	m := a
	if !b.Unknown && b.Up < a.Up {
		m = b
	}
	m.Has, m.Val = a.Has || b.Has, max(a.Val, b.Val)
	if m.Role == "" {
		m.Role = a.Role + b.Role // whichever of the two knows it
		if a.Role != "" && b.Role != "" {
			m.Role = b.Role
		}
	}
	return m
}

// gaugeVal is the last gauge value read for a node.
type gaugeVal struct {
	v  float64
	at time.Time
}

// roleVal is the last role read for a node.
type roleVal struct {
	text string
	at   time.Time
}

// roundGauge keeps two significant digits (never finer than 0.1) to keep noise out of the history.
func roundGauge(v float64) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	step := max(math.Pow(10, math.Floor(math.Log10(math.Abs(v)))-1), 0.1)
	return math.Round(v/step) * step
}

// Edge is the "from → to" calls of one frame.
type Edge struct {
	From, To string
	OK, Fail int64
	US       int64 // p95 latency in microseconds; 0 = unknown

	total int64 // calls from an "as: total" rule: successes = total − failures
}

// Source produces frames: the Collector (probes and metrics) or Demo.
type Source interface {
	Tick(ctx context.Context, now time.Time) (map[string]NodeState, []Edge)
}

type replica struct {
	lastOK time.Time            // last time it counted as alive
	seen   time.Time            // last answer of any kind; a replica is forgotten by this
	series map[string]seriesVal // last values of the series
	primed bool                 // the first scrape only remembers values
}

// seriesVal is the last value read for a series and when. A series that is missing from an answer keeps its
// value for seriesKeep: when it comes back, only what was added since counts — an exporter that answered in
// part, or a series Prometheus dropped for one poll, must not look like a counter that started from zero.
type seriesVal struct {
	v  float64
	at time.Time
}

const seriesKeep = time.Hour

// latency is the last latency of an edge; its counter and histogram may arrive in different frames.
type latency struct {
	us    int64
	until time.Time // shown while fresh
}

type Collector struct {
	cfg    *Config
	client *http.Client
	lookup func(ctx context.Context, host string) ([]string, error)
	want   map[string]bool
	reps   map[string]map[string]*replica // node → ip:port → replica
	aux    map[string]map[string]*replica // same for scrape addresses: series only, no liveness
	gauges map[string]gaugeVal
	roles  map[string]roleVal
	alive  map[string]bool // node has answered at least once
	lat    map[[2]string]latency
	tls    clients
	warner

	links  map[[2]string]bool // edges seen since the start, for placing discovered nodes
	relink bool

	// Prometheus source: polled in the background, a frame takes the answer when it is there.
	promNodes []*Node // nodes with a prom selector, in config order
	promWant  map[string]bool
	orphan    *Node // owner of the series no node claims
	pending   map[[2]string]*spread
	promOK    time.Time // last successful poll
	promSync  bool      // tests: poll inside Tick
	promMu    sync.Mutex
	promBusy  bool
	promAsked time.Time
	promNew   *promPoll

	// Checks of external nodes run in the background; a frame only reads the last results.
	extClient *http.Client
	extMu     sync.Mutex
	ext       map[string]*extCheck // node id + "\x00" + address
}

// extCheck is the last check result of one external address.
type extCheck struct {
	started time.Time
	running bool
	done    bool // at least one check has finished
	ok      bool
}

func NewCollector(cfg *Config) *Collector {
	c := newCollector(cfg)
	if cfg.Prometheus != nil {
		c.promWant = cfg.metrics()
		for i := range cfg.Nodes {
			if n := &cfg.Nodes[i]; len(n.Probe.Prom) > 0 {
				c.promNodes = append(c.promNodes, n)
				c.promWant[n.upMetric()] = true
			}
		}
		if d := cfg.Discover; d != nil && d.Targets != "" {
			c.promWant["up"] = true
		}
	}
	return c
}

func newCollector(cfg *Config) *Collector {
	return &Collector{
		orphan:  &Node{},
		links:   map[[2]string]bool{},
		pending: map[[2]string]*spread{},
		cfg:     cfg,
		client:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second}},
		lookup:  net.DefaultResolver.LookupHost,
		want:    cfg.metrics(),
		reps:    map[string]map[string]*replica{},
		aux:     map[string]map[string]*replica{},
		gauges:  map[string]gaugeVal{},
		roles:   map[string]roleVal{},
		alive:   map[string]bool{},
		lat:     map[[2]string]latency{},
		extClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 8 * time.Second},
		},
		ext: map[string]*extCheck{},
	}
}

// reachable checks an external address: a URL (any status below 500 counts) or host:port (TCP connect).
func (c *Collector) reachable(addr string, isURL bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !isURL {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "replaymap")
	resp, err := c.extClient.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode < 500
}

// external starts the checks that are due and returns the node's state; no data until the first result.
func (c *Collector) external(n *Node, now time.Time) NodeState {
	c.extMu.Lock()
	defer c.extMu.Unlock()
	st := NodeState{Want: n.Replicas, Unknown: true}
	check := func(addr string, isURL bool) {
		key := n.ID + "\x00" + addr
		e := c.ext[key]
		if e == nil {
			e = &extCheck{}
			c.ext[key] = e
		}
		if !e.running && (e.started.IsZero() || now.Sub(e.started) >= time.Duration(n.Probe.Every)) {
			e.running, e.started = true, now
			go func() {
				ok := c.reachable(addr, isURL)
				c.extMu.Lock()
				e.ok, e.done, e.running = ok, true, false
				c.extMu.Unlock()
			}()
		}
		if e.done {
			st.Unknown = false
			if e.ok {
				st.Up++
			}
		}
	}
	for _, u := range n.Probe.URL {
		check(u, true)
	}
	for _, t := range n.Probe.TCP {
		check(t, false)
	}
	return st
}

type probeResult struct {
	node    *Node
	addr    string
	ip      string
	scraped bool
	aux     bool // scrape address: metrics only
	paired  bool // the node checks this host over both http and tcp
	samples []sample
}

// pairs reports whether the node probes host with the other kind of probe as well (http and tcp).
func (n *Node) pairs(host string, isHTTP bool) bool {
	other := n.Probe.HTTP
	if isHTTP {
		other = n.Probe.TCP
	}
	for _, t := range other {
		if tg, err := parseTarget(t); err == nil && strings.EqualFold(tg.host, host) {
			return true
		}
	}
	return false
}

// oneFamily keeps the IPv4 addresses of a name that has both IPv4 and IPv6 ones: in a dual-stack network
// every instance has an address of each family, and counting both would double the replicas.
func oneFamily(ips []string) []string {
	var v4 []string
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
			v4 = append(v4, s)
		}
	}
	if len(v4) == 0 || len(v4) == len(ips) {
		return ips
	}
	return v4
}

// warnProbe logs why a probe failed. A probe that did not fit into the frame says so: the error itself
// would only read "context deadline exceeded".
func (c *Collector) warnProbe(ctx context.Context, key string, err error) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		c.warn(key, "no answer within the frame: a probe has to fit into one tick — raise tick, or read the node from Prometheus (probe.prom)")
	case ctx.Err() != nil: // shutting down
	default:
		c.warn(key, err.Error())
	}
}

// buckets is the per-frame increase of one histogram: upper bound → cumulative count.
type buckets map[float64]float64

func (c *Collector) Tick(ctx context.Context, now time.Time) (map[string]NodeState, []Edge) {
	tick := time.Duration(c.cfg.Tick)
	ctx, cancel := context.WithTimeout(ctx, max(tick-100*time.Millisecond, 150*time.Millisecond))
	defer cancel()

	var (
		mu  sync.Mutex
		ok  []probeResult
		wg  sync.WaitGroup
		run = func(n *Node, target string, isHTTP, aux bool) {
			defer wg.Done()
			tg, err := parseTarget(target)
			if err != nil {
				return
			}
			host, port := tg.host, tg.port
			ips := []string{host}
			if net.ParseIP(host) == nil {
				if ips, err = c.lookup(ctx, host); err != nil {
					stats.scrape(n.ID, false)
					c.warnProbe(ctx, n.ID+" "+target, err) // name does not resolve: no instances
					return
				}
				ips = oneFamily(ips)
			}
			// A tcp address on the host of one of the node's http addresses is a second check of the same
			// replicas, not more replicas: such a replica is alive when both answer.
			paired := !aux && n.pairs(host, isHTTP)
			var inner sync.WaitGroup
			for _, ip := range ips {
				inner.Add(1)
				go func(addr string) {
					defer inner.Done()
					r := probeResult{node: n, addr: addr, scraped: isHTTP, aux: aux, paired: paired}
					r.ip, _, _ = net.SplitHostPort(addr)
					if isHTTP {
						body, err := c.get(ctx, n, tg, addr)
						stats.scrape(n.ID, err == nil)
						if err != nil {
							c.warnProbe(ctx, n.ID+" "+addr, err)
							return
						}
						r.samples = parseSamples(body, c.want)
					} else {
						conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
						stats.scrape(n.ID, err == nil)
						if err != nil {
							c.warnProbe(ctx, n.ID+" "+addr, err)
							return
						}
						conn.Close()
					}
					mu.Lock()
					ok = append(ok, r)
					mu.Unlock()
				}(net.JoinHostPort(ip, port))
			}
			inner.Wait()
		}
	)
	for i := range c.cfg.Nodes {
		n := &c.cfg.Nodes[i]
		if n.Kind == "external" {
			continue // checked on their own schedule, see external()
		}
		for _, t := range n.Probe.HTTP {
			wg.Add(1)
			go run(n, t, true, false)
		}
		for _, t := range n.Probe.TCP {
			wg.Add(1)
			go run(n, t, false, false)
		}
		for _, t := range n.Probe.Scrape {
			wg.Add(1)
			go run(n, t, true, true)
		}
	}
	wg.Wait()

	acc := map[[2]string]*Edge{}
	hist := map[[2]string]buckets{}
	seenGauge := map[string]float64{}
	seenRole := map[string]string{}
	c.ingest(ok, now, acc, hist, seenGauge, seenRole)
	fresh := time.Duration(c.cfg.Fade) * tick
	c.keepLatency(hist, now.Add(fresh))
	if c.cfg.Prometheus != nil {
		c.promStart(now)
		if res, ok := c.promTake(now); ok {
			pacc, phist := map[[2]string]*Edge{}, map[[2]string]buckets{}
			c.ingest(res, now, pacc, phist, seenGauge, seenRole)
			c.promSpread(pacc)
			c.keepLatency(phist, now.Add(fresh+time.Duration(c.cfg.Prometheus.Every)))
		}
		c.promRelease(acc)
	}

	// One slow scrape is not an outage: a replica stays alive for down_after frames.
	// What comes from Prometheus stays for a poll interval and a half.
	grace := time.Duration(c.cfg.DownAfter-1)*tick + tick/2
	promHold, forgetAfter := time.Duration(0), time.Minute
	if p := c.cfg.Prometheus; p != nil {
		promHold = time.Duration(p.Every)*3/2 + tick
		forgetAfter = max(forgetAfter, 4*time.Duration(p.Every))
	}
	hold := func(n *Node) time.Duration {
		if n.fromProm() {
			return promHold
		}
		return grace
	}
	for id, v := range seenGauge {
		c.gauges[id] = gaugeVal{roundGauge(v), now}
	}
	for id, text := range seenRole {
		c.roles[id] = roleVal{text, now}
	}
	nodes := map[string]NodeState{}
	for _, n := range c.cfg.all() {
		if n.Kind == "external" {
			if n.probed() {
				nodes[n.ID] = c.external(n, now)
			}
			continue
		}
		st := NodeState{Want: n.Replicas, Unknown: n.Optional && !c.alive[n.ID]}
		if n.viaTargets {
			st.Want = n.want
		}
		if n.promLive() && now.Sub(c.promOK) > promHold {
			st.Unknown = true // Prometheus does not answer: the state is not known, which is not "offline"
		}
		for addr, rep := range c.reps[n.ID] {
			switch age, gone := now.Sub(rep.lastOK), now.Sub(rep.seen) > forgetAfter; {
			case n.promLive():
				// Alive = reported up by the last poll that succeeded.
				if !st.Unknown && !rep.lastOK.Before(c.promOK) {
					st.Up++
				} else if gone {
					delete(c.reps[n.ID], addr)
				}
			case age <= hold(n):
				st.Up++
			case gone:
				delete(c.reps[n.ID], addr) // an old IP address will not come back
			}
		}
		if g, ok := c.gauges[n.ID]; ok && now.Sub(g.at) <= hold(n) {
			st.Has, st.Val = true, g.v
		}
		if ro, ok := c.roles[n.ID]; ok && now.Sub(ro.at) <= hold(n) {
			st.Role = ro.text
		}
		for addr, rep := range c.aux[n.ID] {
			if now.Sub(rep.seen) > forgetAfter {
				delete(c.aux[n.ID], addr)
			}
		}
		nodes[n.ID] = st
	}
	for addr, rep := range c.aux[""] {
		if now.Sub(rep.seen) > forgetAfter {
			delete(c.aux[""], addr)
		}
	}
	edges := c.cfg.finish(acc)
	if c.cfg.Discover != nil && (c.relink || c.cfg.dirty) {
		c.cfg.placeFound(c.links)
		c.relink = false
	}
	// Latency is attached only while it is fresh.
	for i := range edges {
		k := [2]string{edges[i].From, edges[i].To}
		if l, ok := c.lat[k]; ok && !now.After(l.until) {
			edges[i].US = l.us
		}
	}
	for k, l := range c.lat {
		if now.After(l.until) {
			delete(c.lat, k)
		}
	}
	return nodes, edges
}

// ingest takes the answers of one round of probes: marks replicas alive and turns the increase of their
// counters into calls.
func (c *Collector) ingest(ok []probeResult, now time.Time, acc map[[2]string]*Edge, hist map[[2]string]buckets, seenGauge map[string]float64, seenRole map[string]string) {
	// The tcp half of a paired check comes first: the http half needs to know about it.
	tcpOK := map[[2]string]bool{}
	for _, r := range ok {
		if r.paired && !r.scraped {
			tcpOK[[2]string{r.node.ID, r.ip}] = true
		}
	}
	for _, r := range ok {
		if r.paired && !r.scraped {
			continue
		}
		byNode := c.reps
		if r.aux {
			byNode = c.aux
		}
		reps := byNode[r.node.ID]
		if reps == nil {
			reps = map[string]*replica{}
			byNode[r.node.ID] = reps
		}
		rep := reps[r.addr]
		if rep == nil {
			rep = &replica{}
			reps[r.addr] = rep
		}
		rep.seen = now
		if !r.paired || tcpOK[[2]string{r.node.ID, r.ip}] {
			rep.lastOK = now
			if !r.aux {
				c.alive[r.node.ID] = true
			}
		}
		if !r.scraped {
			continue
		}
		if rep.series == nil {
			rep.series = make(map[string]seriesVal, len(r.samples))
		}
		for _, s := range r.samples {
			prev, seen := rep.series[s.key]
			rep.series[s.key] = seriesVal{s.value, now}
			if g := r.node.gauge; g != nil && g.Metric == s.name && all(g.match, s.labels) {
				if v, seen := seenGauge[r.node.ID]; !seen || s.value > v {
					seenGauge[r.node.ID] = s.value
				}
			}
			if ro := r.node.role; ro != nil && ro.Metric == s.name && all(ro.match, s.labels) {
				if text, ok := ro.Values[strconv.FormatFloat(s.value, 'g', -1, 64)]; ok {
					seenRole[r.node.ID] = text
				}
			}
			if !rep.primed {
				continue
			}
			// A series never seen before starts from zero; a value below the previous one means a restart.
			delta := s.value
			if seen && s.value >= prev.v {
				delta = s.value - prev.v
			}
			// Zero increases pass too: a histogram needs all of its bounds.
			c.route(acc, hist, r.node, s, delta, now)
		}
		rep.primed = true
		if len(rep.series) > len(r.samples) { // some series were not in this answer: forget the long gone
			for k, v := range rep.series {
				if now.Sub(v.at) > seriesKeep {
					delete(rep.series, k)
				}
			}
		}
	}
}

func (c *Collector) keepLatency(hist map[[2]string]buckets, until time.Time) {
	for k, b := range hist {
		if us := quantileUS(b, 0.95); us > 0 {
			c.lat[k] = latency{us, until}
		}
	}
}

// get fetches the metrics of one replica: addr is its ip:port, the name stays in Host and in the TLS check.
func (c *Collector) get(ctx context.Context, n *Node, tg target, addr string) ([]byte, error) {
	name, auth := c.cfg.authFor(n)
	client, scheme := c.client, "http"
	if tg.https {
		var err error
		if client, err = c.tls.get(name, auth, tg.host); err != nil {
			return nil, err
		}
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+addr+"/"+tg.path, nil)
	if err != nil {
		return nil, err
	}
	if tg.https {
		req.Host = net.JoinHostPort(tg.host, tg.port)
	}
	if err := auth.apply(req); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// route applies the calls rules to the increase of one series.
func (c *Collector) route(acc map[[2]string]*Edge, hist map[[2]string]buckets, self *Node, s sample, delta float64, now time.Time) {
	for i := range c.cfg.Calls {
		r := &c.cfg.Calls[i]
		isCalls := r.Metric != "" && r.Metric == s.name
		isLatency := r.Latency != "" && r.Latency+"_bucket" == s.name
		if !isCalls && !isLatency {
			continue
		}
		if (r.on != nil && !r.on[self.ID]) || !all(r.match, s.labels) || anyOf(r.skip, s.labels) {
			continue
		}
		from, to := r.end(c.cfg, r.From, self, s.labels, now), r.end(c.cfg, r.To, self, s.labels, now)
		if from == "" || to == "" || from == to {
			continue
		}
		if c.cfg.Discover != nil {
			// Remember who can call whom, even before the first call: discovered nodes are placed by it
			// and kept for as long as their series exist.
			if k := [2]string{from, to}; !c.links[k] {
				c.links[k], c.relink = true, true
			}
			for _, id := range [2]string{from, to} {
				if n := c.cfg.byID[id]; n.found {
					n.seen = now.UnixMilli()
				}
			}
		}
		if isLatency {
			le, err := strconv.ParseFloat(s.labels["le"], 64)
			if err != nil {
				continue
			}
			k := [2]string{from, to}
			if hist[k] == nil {
				hist[k] = buckets{}
			}
			hist[k][le] += delta // replicas and label sets add up into one edge
			continue
		}
		n := int64(math.Round(delta))
		switch {
		case n <= 0:
		case r.As == "total":
			edge(acc, from, to).total += n
		default:
			add(acc, from, to, n, r.As == "fail" || (len(r.fail) > 0 && all(r.fail, s.labels)))
		}
	}
}

// quantileUS estimates a histogram quantile in microseconds (bounds are seconds), like histogram_quantile.
func quantileUS(b buckets, q float64) int64 {
	bounds := make([]float64, 0, len(b))
	for le := range b {
		bounds = append(bounds, le)
	}
	sort.Float64s(bounds)
	if len(bounds) == 0 {
		return 0
	}
	total := b[bounds[len(bounds)-1]]
	if total <= 0 {
		return 0
	}
	rank := q * total
	prevLE, prevN := 0.0, 0.0
	for _, le := range bounds {
		n := b[le]
		if n >= rank {
			if math.IsInf(le, 1) {
				return int64(prevLE * 1e6)
			}
			v := le
			if n > prevN {
				v = prevLE + (le-prevLE)*(rank-prevN)/(n-prevN)
			}
			return max(int64(v*1e6), 1)
		}
		prevLE, prevN = le, n
	}
	return int64(prevLE * 1e6)
}

func (r *Rule) end(cfg *Config, spec string, self *Node, labels map[string]string, now time.Time) string {
	switch {
	case spec == "$self":
		return self.ID
	case strings.HasPrefix(spec, "$label."):
		v := labels[strings.TrimPrefix(spec, "$label.")]
		if a, ok := r.Alias[v]; ok {
			v = a
		}
		if cfg.byID[v] == nil && !cfg.discover(v, now) {
			return "" // dependency that is not in the topology
		}
		return v
	}
	return spec
}

func all(res map[string]*regexp.Regexp, labels map[string]string) bool {
	for k, re := range res {
		if !re.MatchString(labels[k]) {
			return false
		}
	}
	return true
}

func anyOf(res map[string]*regexp.Regexp, labels map[string]string) bool {
	for k, re := range res {
		if re.MatchString(labels[k]) {
			return true
		}
	}
	return false
}

func edge(acc map[[2]string]*Edge, from, to string) *Edge {
	k := [2]string{from, to}
	e := acc[k]
	if e == nil {
		e = &Edge{From: from, To: to}
		acc[k] = e
	}
	return e
}

func add(acc map[[2]string]*Edge, from, to string, n int64, fail bool) {
	if e := edge(acc, from, to); fail {
		e.Fail += n
	} else {
		e.OK += n
	}
}

// finish settles "as: total" counters, adds relay hops (pgbouncer → db) and sorts the edges.
func (cfg *Config) finish(acc map[[2]string]*Edge) []Edge {
	direct := make([]Edge, 0, len(acc))
	for _, e := range acc {
		e.OK += max(e.total-e.Fail, 0)
		e.total = 0
		direct = append(direct, *e)
	}
	for _, e := range direct {
		for hop := cfg.byID[e.To]; hop != nil && hop.Relay != ""; hop = cfg.byID[hop.Relay] {
			add(acc, hop.ID, hop.Relay, e.OK, false)
			add(acc, hop.ID, hop.Relay, e.Fail, true)
		}
	}
	out := make([]Edge, 0, len(acc))
	for _, e := range acc {
		if e.OK+e.Fail > 0 {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}
