package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// PromSource is a Prometheus-compatible server replaymap reads series from instead of scraping the targets itself.
type PromSource struct {
	URL      string   `yaml:"url"`      // base address: http://prometheus:9090
	Auth     string   `yaml:"auth"`     // profile from the auth section
	Every    Duration `yaml:"every"`    // how often to ask; set it to the scrape interval of the server. Default 15s
	Selector string   `yaml:"selector"` // extra label matchers for every query: namespace="shop"

	base *url.URL
}

func (p *PromSource) validate(c *Config) error {
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("url %q must be a full http(s) URL", p.URL)
	}
	p.base = u
	if p.Auth != "" && c.Auth[p.Auth] == nil {
		return fmt.Errorf("auth refers to unknown profile %q", p.Auth)
	}
	if p.Every == 0 {
		p.Every = Duration(15 * time.Second)
	}
	if p.Every < c.Tick || time.Duration(p.Every) < time.Second {
		return fmt.Errorf("every %s: the minimum is one frame and 1s", time.Duration(p.Every))
	}
	if strings.ContainsAny(p.Selector, "{}") {
		return fmt.Errorf("selector %q: label matchers only, without braces", p.Selector)
	}
	return nil
}

// promPoll is the answer to one query: every wanted series with its current value.
type promPoll struct {
	samples []sample
	err     error
}

// query asks for the current value of all wanted series in one request.
func (c *Collector) promQuery(ctx context.Context) ([]sample, error) {
	p := c.cfg.Prometheus
	names := make([]string, 0, len(c.promWant))
	for name := range c.promWant {
		names = append(names, regexp.QuoteMeta(name))
	}
	sort.Strings(names)
	q := `{__name__=~"` + strings.Join(names, "|") + `"`
	if p.Selector != "" {
		q += "," + p.Selector
	}
	q += "}"

	client := c.client
	var auth *Auth
	if p.Auth != "" {
		auth = c.cfg.Auth[p.Auth]
	}
	if p.base.Scheme == "https" {
		var err error
		if client, err = c.tls.get("prometheus\x00"+p.Auth, auth, p.base.Hostname()); err != nil {
			return nil, err
		}
	}
	endpoint := strings.TrimRight(p.URL, "/") + "/api/v1/query"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(url.Values{"query": {q}}.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := auth.apply(req); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("HTTP %d: not a Prometheus API answer", resp.StatusCode)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, out.Error)
	}
	samples := make([]sample, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		text, _ := r.Value[1].(string)
		v, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(v) {
			continue
		}
		s := sample{name: r.Metric["__name__"], labels: r.Metric, value: v}
		delete(s.labels, "__name__")
		s.key = seriesKey(s.name, s.labels)
		samples = append(samples, s)
	}
	return samples, nil
}

func seriesKey(name string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	for _, k := range keys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	return b.String()
}

// promStart asks Prometheus in the background when the next poll is due; a frame never waits for the answer.
// Whatever a poll brings is spread over a whole interval, see promSpread.
func (c *Collector) promStart(now time.Time) {
	every := time.Duration(c.cfg.Prometheus.Every)
	c.promMu.Lock()
	defer c.promMu.Unlock()
	// Twice per interval: with equal periods a poll could land just before a scrape every time and see nothing new.
	if c.promBusy || (!c.promAsked.IsZero() && now.Sub(c.promAsked) < max(every/2, time.Second)) {
		return
	}
	c.promBusy, c.promAsked = true, now
	poll := func() {
		// Not the frame's context: the answer may come after the frame is over.
		qctx, cancel := context.WithTimeout(context.Background(), min(every, 10*time.Second))
		defer cancel()
		samples, err := c.promQuery(qctx)
		if err != nil {
			stats.promErr.Add(1)
		} else {
			stats.promOK.Add(1)
			stats.promLast.Store(time.Now().UnixMilli())
		}
		c.promMu.Lock()
		c.promNew, c.promBusy = &promPoll{samples, err}, false
		c.promMu.Unlock()
	}
	if c.promSync {
		c.promMu.Unlock()
		poll()
		c.promMu.Lock()
		return
	}
	go poll()
}

// promTake turns a finished poll into probe results: each series goes to the first node whose selector
// matches it, one replica per value of the instance label. A series no node claims is kept for the rules
// that take both ends from labels.
func (c *Collector) promTake(now time.Time) ([]probeResult, bool) {
	c.promMu.Lock()
	poll := c.promNew
	c.promNew = nil
	c.promMu.Unlock()
	if poll == nil {
		return nil, false
	}
	if poll.err != nil {
		c.warn("prometheus "+c.cfg.Prometheus.URL, poll.err.Error())
		return nil, false
	}
	c.promOK = now
	type key struct {
		node *Node
		inst string
	}
	series := map[key][]sample{}
	up := map[key]bool{}
	var order []key
	targets := map[*Node]int{} // discovered node → targets Prometheus knows for it
	byLabel := ""
	if d := c.cfg.Discover; d != nil {
		byLabel = d.Targets
	}
	for _, s := range poll.samples {
		owner := c.orphan
		for _, n := range c.promNodes {
			if all(n.Probe.prom, s.labels) {
				owner = n
				break
			}
		}
		if owner == c.orphan && byLabel != "" {
			if n := c.cfg.byID[s.labels[byLabel]]; n != nil && n.found {
				owner = n
				if s.name == "up" {
					targets[n]++
				}
			}
		}
		if owner == c.orphan && !c.want[s.name] {
			continue // liveness of targets that are no node's
		}
		k := key{owner, s.labels["instance"]}
		if _, seen := series[k]; !seen {
			order = append(order, k)
			series[k] = nil
		}
		if owner != c.orphan && s.name == owner.upMetric() {
			up[k] = up[k] || s.value != 0
			if s.name == "up" {
				continue // the target's own liveness is not a series of the node
			}
		}
		series[k] = append(series[k], s)
	}
	// A discovered node with targets is a service with replicas; without them it is a bare call end again.
	for _, n := range c.cfg.found {
		kind := "external"
		if n.want, n.viaTargets = targets[n], targets[n] > 0; n.viaTargets {
			kind = "service"
		}
		if n.Kind != kind {
			n.Kind, c.cfg.dirty = kind, true
		}
	}
	out := make([]probeResult, 0, len(order))
	for _, k := range order {
		// The series say the replica is alive only when Prometheus is the node's liveness check and reports it up.
		live := k.node != c.orphan && k.node.promLive() && up[k]
		out = append(out, probeResult{node: k.node, addr: k.inst, scraped: true, aux: !live, samples: series[k]})
	}
	return out, true
}

// spread holds the calls of one poll interval and releases them evenly, frame by frame, until the next poll.
type spread struct {
	ok, fail, total int64
	frames          int
}

func (c *Collector) promSpread(acc map[[2]string]*Edge) {
	frames := max(int(time.Duration(c.cfg.Prometheus.Every)/time.Duration(c.cfg.Tick)), 1)
	for k, e := range acc {
		p := c.pending[k]
		if p == nil {
			p = &spread{}
			c.pending[k] = p
		}
		p.ok, p.fail, p.total, p.frames = p.ok+e.OK, p.fail+e.Fail, p.total+e.total, frames
	}
}

func (c *Collector) promRelease(acc map[[2]string]*Edge) {
	part := func(left *int64, frames int) int64 {
		n := (*left + int64(frames) - 1) / int64(frames)
		*left -= n
		return n
	}
	for k, p := range c.pending {
		e := edge(acc, k[0], k[1])
		e.OK += part(&p.ok, p.frames)
		e.Fail += part(&p.fail, p.frames)
		e.total += part(&p.total, p.frames)
		if p.frames--; p.frames <= 0 {
			delete(c.pending, k)
		}
	}
}
