package main

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the topology plus the rules that turn Prometheus counters into calls.
type Config struct {
	Title      string           `yaml:"title"`      // page header text
	Lang       string           `yaml:"lang"`       // UI language: en (default) or ru
	Tick       Duration         `yaml:"tick"`       // frame length
	Fade       int              `yaml:"fade"`       // silent frames before a line turns grey
	DownAfter  int              `yaml:"down_after"` // silent frames before a replica counts as dead
	Slow       Duration         `yaml:"slow"`       // latency that highlights an edge; 0 = never
	Nodes      []Node           `yaml:"nodes"`
	Calls      []Rule           `yaml:"calls"`
	Gauges     []Gauge          `yaml:"gauges"`
	Roles      []Role           `yaml:"roles"`
	Auth       map[string]*Auth `yaml:"auth"` // credentials and TLS for fetching metrics, by name
	Prometheus *PromSource      `yaml:"prometheus"`
	Discover   *Discover        `yaml:"discover"`

	byID  map[string]*Node
	found []*Node // discovered nodes; also in byID
	dirty bool    // the set of nodes or their placement changed: the page has to be rebuilt
	full  bool    // the discovery limit was reported
}

type Node struct {
	ID       string   `yaml:"id"`
	Title    string   `yaml:"title"`    // label on the graph; defaults to id
	Note     string   `yaml:"note"`     // small caption under the title
	Kind     string   `yaml:"kind"`     // service | worker | store | external
	Group    string   `yaml:"group"`    // domain shared by a service, its workers and its database
	Tags     []string `yaml:"tags"`     // free labels; the map can focus on a tag
	Needs    []string `yaml:"needs"`    // declared dependencies, dashed until the first call
	Tier     int      `yaml:"tier"`     // graph column, left to right
	Replicas int      `yaml:"replicas"` // expected replica count; defaults to 1
	Optional bool     `yaml:"optional"` // "no data" instead of "offline" until the first answer
	Slow     Duration `yaml:"slow"`     // slow threshold for calls into this node
	Probe    Probe    `yaml:"probe"`
	Relay    string   `yaml:"relay"` // calls into this node are drawn onwards to relay (pgbouncer → db)

	gauge *Gauge
	role  *Role

	found      bool  // discovered from a call, not written in the config
	viaTargets bool  // discovered node that Prometheus knows targets for
	want       int   // their number
	seen       int64 // unix ms when a series naming a discovered node was last read
}

// Probe holds host:port[/path] addresses; a name resolves to all of its IPs, one replica each.
// HTTP is also scraped for metrics; Scrape is metrics only and says nothing about liveness.
// An HTTP or Scrape address may start with https://.
type Probe struct {
	HTTP   []string `yaml:"http"`
	TCP    []string `yaml:"tcp"`
	Scrape []string `yaml:"scrape"`
	Auth   string   `yaml:"auth"` // profile from the auth section; "none" turns the default profile off

	// Prom selects the node's targets in Prometheus by labels (regex, whole value): their series are the node's
	// metrics and, unless the node has a tcp probe, the targets that are up are its replicas.
	Prom     map[string]string `yaml:"prom"`
	UpMetric string            `yaml:"up_metric"` // series that tells a target is alive (non-zero); defaults to "up"

	prom  map[string]*regexp.Regexp
	URL   []string `yaml:"url"`   // external nodes only: full http(s) URLs
	Every Duration `yaml:"every"` // external nodes only: check interval; defaults to 60s
}

// probed reports whether an external node has reachability checks.
func (n *Node) probed() bool { return n.Kind == "external" && len(n.Probe.URL)+len(n.Probe.TCP) > 0 }

func (p Probe) scraped() bool { return len(p.HTTP)+len(p.Scrape)+len(p.Prom) > 0 }

// promLive reports whether Prometheus decides if the node is alive.
func (n *Node) promLive() bool { return n.fromProm() && len(n.Probe.TCP) == 0 }

// fromProm reports whether the node's series come from Prometheus.
func (n *Node) fromProm() bool { return len(n.Probe.Prom) > 0 || n.viaTargets }

func (n *Node) upMetric() string {
	if n.Probe.UpMetric != "" {
		return n.Probe.UpMetric
	}
	return "up"
}

// Gauge shows one current value on a node (replication lag, queue length); the highest matching series wins.
type Gauge struct {
	Metric string            `yaml:"metric"`
	On     []string          `yaml:"on"`    // nodes to show it on
	Name   string            `yaml:"name"`  // caption; defaults to the metric name
	Unit   string            `yaml:"unit"`  // "s" formats the value as a duration
	Warn   float64           `yaml:"warn"`  // value that highlights the node; 0 = never
	Match  map[string]string `yaml:"match"` // labels the series must match (regex, whole value)

	match map[string]*regexp.Regexp
}

// Role shows what a node currently is ("primary", "standby"), read from a metric value.
type Role struct {
	Metric string            `yaml:"metric"`
	On     []string          `yaml:"on"`     // nodes to show it on
	Values map[string]string `yaml:"values"` // metric value → text: { "0": primary, "1": standby }
	Match  map[string]string `yaml:"match"`  // labels the series must match (regex, whole value)

	match map[string]*regexp.Regexp
}

// Rule maps one counter and/or histogram to a graph edge.
// From/To: a node id, "$self" (the scraped node) or "$label.<name>".
type Rule struct {
	Metric  string            `yaml:"metric"`  // counter; its per-frame increase is the call count
	Latency string            `yaml:"latency"` // histogram base name (without _bucket)
	On      []string          `yaml:"on"`      // source nodes; empty = every node with an http probe
	From    string            `yaml:"from"`    // defaults to $self
	To      string            `yaml:"to"`      // defaults to $self
	Match   map[string]string `yaml:"match"`   // labels the series must match (regex, whole value)
	Skip    map[string]string `yaml:"skip"`    // drop the series if any of these match
	Fail    map[string]string `yaml:"fail"`    // count as failures if all of these match
	As      string            `yaml:"as"`      // "fail": all failures; "total": includes failures of another rule
	Alias   map[string]string `yaml:"alias"`   // label value → node id (postgres → pgbouncer)

	on                map[string]bool
	match, skip, fail map[string]*regexp.Regexp
}

func (r *Rule) name() string {
	if r.Metric != "" {
		return r.Metric
	}
	return r.Latency
}

type Duration time.Duration

func (d *Duration) UnmarshalYAML(v *yaml.Node) error {
	x, err := parseDuration(v.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", v.Line, err)
	}
	*d = Duration(x)
	return nil
}

// Set and String make a Duration a command-line flag.
func (d *Duration) Set(s string) error {
	x, err := parseDuration(s)
	if err == nil {
		*d = Duration(x)
	}
	return err
}

func (d *Duration) String() string { return time.Duration(*d).String() }

// parseDuration is time.ParseDuration plus days in front: "30d", "1d12h".
func parseDuration(s string) (time.Duration, error) {
	head, rest, ok := strings.Cut(s, "d")
	if !ok {
		return time.ParseDuration(s)
	}
	days, err := strconv.ParseUint(head, 10, 32)
	if err != nil || days > 36500 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	d := time.Duration(days) * 24 * time.Hour
	if rest != "" {
		x, err := time.ParseDuration(rest)
		if err != nil || x < 0 {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		d += x
	}
	return d, nil
}

func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(raw)
}

func ParseConfig(raw []byte) (*Config, error) {
	c := &Config{Tick: Duration(time.Second), Fade: 8, DownAfter: 2}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true) // a typo in a key is an error
	if err := dec.Decode(c); err != nil {
		return nil, err
	}
	if time.Duration(c.Tick) < 200*time.Millisecond {
		return nil, fmt.Errorf("tick %s: the minimum is 200ms", time.Duration(c.Tick))
	}
	if c.Fade < 1 || c.DownAfter < 1 {
		return nil, fmt.Errorf("fade and down_after must be ≥ 1")
	}
	if c.Lang != "" && c.Lang != "en" && c.Lang != "ru" {
		return nil, fmt.Errorf("lang %q: expected en or ru", c.Lang)
	}
	for name, a := range c.Auth {
		if name == "none" || a == nil {
			return nil, fmt.Errorf("auth %q: an empty profile or the reserved name \"none\"", name)
		}
		if err := a.validate(); err != nil {
			return nil, fmt.Errorf("auth %q: %w", name, err)
		}
	}
	if c.Prometheus != nil {
		if err := c.Prometheus.validate(c); err != nil {
			return nil, fmt.Errorf("prometheus: %w", err)
		}
	}
	if d := c.Discover; d != nil {
		if d.Targets != "" && c.Prometheus == nil {
			return nil, fmt.Errorf("discover: targets needs the prometheus section")
		}
		if d.Limit == 0 {
			d.Limit = 200
		}
		if d.Limit < 0 {
			return nil, fmt.Errorf("discover: limit must be positive")
		}
	}
	c.byID = map[string]*Node{}
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if !validID(n.ID) {
			return nil, fmt.Errorf("node #%d: id %q: expected 1 to 80 characters, not starting with \"$\", without \">\" and control characters", i+1, n.ID)
		}
		if c.byID[n.ID] != nil {
			return nil, fmt.Errorf("node %q is declared twice", n.ID)
		}
		if n.Title == "" {
			n.Title = n.ID
		}
		seenTag := map[string]bool{}
		for _, tag := range n.Tags {
			if tag == "" || strings.ContainsAny(tag, " \t,") {
				return nil, fmt.Errorf("node %q: tag %q must be one word without spaces or commas", n.ID, tag)
			}
			if seenTag[tag] {
				return nil, fmt.Errorf("node %q: tag %q is listed twice", n.ID, tag)
			}
			seenTag[tag] = true
		}
		if n.Replicas == 0 {
			n.Replicas = 1
		}
		switch n.Kind {
		case "service", "worker", "store":
			if len(n.Probe.HTTP)+len(n.Probe.TCP)+len(n.Probe.Prom) == 0 {
				return nil, fmt.Errorf("node %q: needs a probe (http, tcp or prom); otherwise use kind: external", n.ID)
			}
			if len(n.Probe.URL) != 0 || n.Probe.Every != 0 {
				return nil, fmt.Errorf("node %q: probe.url and probe.every are for external nodes", n.ID)
			}
		case "external":
			if len(n.Probe.HTTP)+len(n.Probe.Scrape)+len(n.Probe.Prom) != 0 {
				return nil, fmt.Errorf("node %q: an external node takes probe.url or probe.tcp, not http, scrape or prom", n.ID)
			}
			for _, raw := range n.Probe.URL {
				if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return nil, fmt.Errorf("node %q: probe.url %q must be a full http(s) URL", n.ID, raw)
				}
			}
			if !n.probed() && n.Probe.Every != 0 {
				return nil, fmt.Errorf("node %q: probe.every without probe.url or probe.tcp", n.ID)
			}
			if n.probed() {
				if n.Probe.Every == 0 {
					n.Probe.Every = Duration(time.Minute)
				}
				if time.Duration(n.Probe.Every) < 5*time.Second {
					return nil, fmt.Errorf("node %q: probe.every %s: the minimum is 5s", n.ID, time.Duration(n.Probe.Every))
				}
				n.Replicas = len(n.Probe.URL) + len(n.Probe.TCP)
			}
		default:
			return nil, fmt.Errorf("node %q: kind must be service, worker, store or external", n.ID)
		}
		for _, addr := range append(append([]string{}, n.Probe.HTTP...), n.Probe.Scrape...) {
			if _, err := parseTarget(addr); err != nil {
				return nil, fmt.Errorf("node %q: %w", n.ID, err)
			}
		}
		for _, addr := range n.Probe.TCP {
			if t, err := parseTarget(addr); err != nil || t.path != "" || strings.Contains(addr, "://") {
				return nil, fmt.Errorf("node %q: tcp address %q: expected host:port", n.ID, addr)
			}
		}
		if len(n.Probe.Prom) > 0 {
			if c.Prometheus == nil {
				return nil, fmt.Errorf("node %q: probe.prom needs the prometheus section", n.ID)
			}
			if len(n.Probe.HTTP)+len(n.Probe.Scrape) != 0 {
				return nil, fmt.Errorf("node %q: probe.prom cannot be mixed with http or scrape addresses", n.ID)
			}
			var err error
			if n.Probe.prom, err = compileAll(n.Probe.Prom); err != nil {
				return nil, fmt.Errorf("node %q: probe.prom: %w", n.ID, err)
			}
		} else if n.Probe.UpMetric != "" {
			return nil, fmt.Errorf("node %q: probe.up_metric needs probe.prom", n.ID)
		}
		if a := n.Probe.Auth; a != "" && a != "none" {
			if c.Auth[a] == nil {
				return nil, fmt.Errorf("node %q: probe.auth refers to unknown profile %q", n.ID, a)
			}
			if len(n.Probe.HTTP)+len(n.Probe.Scrape) == 0 {
				return nil, fmt.Errorf("node %q: probe.auth needs an http or scrape address", n.ID)
			}
		}
		c.byID[n.ID] = n
	}
	for _, n := range c.Nodes {
		for _, d := range n.Needs {
			if c.byID[d] == nil || d == n.ID {
				return nil, fmt.Errorf("node %q: needs refers to unknown node %q", n.ID, d)
			}
		}
		seen := map[string]bool{n.ID: true}
		for r := n.Relay; r != ""; r = c.byID[r].Relay {
			if c.byID[r] == nil {
				return nil, fmt.Errorf("node %q: relay refers to unknown node %q", n.ID, r)
			}
			if seen[r] {
				return nil, fmt.Errorf("node %q: relay forms a loop", n.ID)
			}
			seen[r] = true
		}
	}
	for i := range c.Calls {
		r := &c.Calls[i]
		if r.Metric == "" && r.Latency == "" {
			return nil, fmt.Errorf("calls #%d: neither metric nor latency is set", i+1)
		}
		if r.From == "" {
			r.From = "$self"
		}
		if r.To == "" {
			r.To = "$self"
		}
		if r.From == r.To {
			return nil, fmt.Errorf("calls %s: from and to are the same (%s)", r.name(), r.From)
		}
		if r.As != "" && r.As != "fail" && r.As != "total" {
			return nil, fmt.Errorf("calls %s: as must be fail or total", r.name())
		}
		if r.As != "" && r.Metric == "" {
			return nil, fmt.Errorf("calls %s: as needs a metric", r.name())
		}
		for _, end := range []string{r.From, r.To} {
			if !strings.HasPrefix(end, "$") && c.byID[end] == nil {
				return nil, fmt.Errorf("calls %s: unknown node %q", r.name(), end)
			}
			if strings.HasPrefix(end, "$") && end != "$self" && !strings.HasPrefix(end, "$label.") {
				return nil, fmt.Errorf("calls %s: %q — expected $self or $label.<name>", r.name(), end)
			}
		}
		for _, to := range r.Alias {
			if c.byID[to] == nil {
				return nil, fmt.Errorf("calls %s: alias refers to unknown node %q", r.name(), to)
			}
		}
		if len(r.On) > 0 {
			r.on = map[string]bool{}
			for _, id := range r.On {
				if n := c.byID[id]; n == nil || !n.Probe.scraped() {
					return nil, fmt.Errorf("calls %s: on %q — no such node with an http probe, a scrape address or a prom selector", r.name(), id)
				}
				r.on[id] = true
			}
		}
		var err error
		if r.match, err = compileAll(r.Match); err == nil {
			if r.skip, err = compileAll(r.Skip); err == nil {
				r.fail, err = compileAll(r.Fail)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("calls %s: %w", r.name(), err)
		}
	}
	for i := range c.Gauges {
		g := &c.Gauges[i]
		if g.Metric == "" || len(g.On) == 0 {
			return nil, fmt.Errorf("gauges #%d: metric and on are required", i+1)
		}
		if g.Name == "" {
			g.Name = g.Metric
		}
		if g.Warn < 0 {
			return nil, fmt.Errorf("gauges %s: warn must not be negative", g.Metric)
		}
		for _, id := range g.On {
			n := c.byID[id]
			if n == nil || !n.Probe.scraped() {
				return nil, fmt.Errorf("gauges %s: on %q — no such node with an http probe, a scrape address or a prom selector", g.Metric, id)
			}
			if n.gauge != nil {
				return nil, fmt.Errorf("gauges %s: node %q already has a gauge (%s)", g.Metric, id, n.gauge.Metric)
			}
			n.gauge = g
		}
		var err error
		if g.match, err = compileAll(g.Match); err != nil {
			return nil, fmt.Errorf("gauges %s: %w", g.Metric, err)
		}
	}
	for i := range c.Roles {
		r := &c.Roles[i]
		if r.Metric == "" || len(r.On) == 0 || len(r.Values) == 0 {
			return nil, fmt.Errorf("roles #%d: metric, on and values are required", i+1)
		}
		for _, id := range r.On {
			n := c.byID[id]
			if n == nil || !n.Probe.scraped() {
				return nil, fmt.Errorf("roles %s: on %q — no such node with an http probe, a scrape address or a prom selector", r.Metric, id)
			}
			if n.role != nil {
				return nil, fmt.Errorf("roles %s: node %q already has a role (%s)", r.Metric, id, n.role.Metric)
			}
			n.role = r
		}
		var err error
		if r.match, err = compileAll(r.Match); err != nil {
			return nil, fmt.Errorf("roles %s: %w", r.Metric, err)
		}
	}
	return c, nil
}

// authFor returns the node's auth profile and its name: the one it names, else "default" when declared.
func (c *Config) authFor(n *Node) (string, *Auth) {
	switch name := n.Probe.Auth; {
	case name == "none":
		return "", nil
	case name != "":
		return name, c.Auth[name]
	case c.Auth["default"] != nil:
		return "default", c.Auth["default"]
	}
	return "", nil
}

func compileAll(m map[string]string) (map[string]*regexp.Regexp, error) {
	out := make(map[string]*regexp.Regexp, len(m))
	for k, v := range m {
		re, err := regexp.Compile("^(?:" + v + ")$")
		if err != nil {
			return nil, err
		}
		out[k] = re
	}
	return out, nil
}

// metrics lists the series names worth looking for in a /metrics body.
func (c *Config) metrics() map[string]bool {
	m := map[string]bool{}
	for _, r := range c.Calls {
		if r.Metric != "" {
			m[r.Metric] = true
		}
		if r.Latency != "" {
			m[r.Latency+"_bucket"] = true
		}
	}
	for _, g := range c.Gauges {
		m[g.Metric] = true
	}
	for _, r := range c.Roles {
		m[r.Metric] = true
	}
	return m
}

// slowUS is the latency threshold in microseconds for calls into a node; 0 = none.
func (c *Config) slowUS(n *Node) int64 {
	if n.Slow > 0 {
		return time.Duration(n.Slow).Microseconds()
	}
	return time.Duration(c.Slow).Microseconds()
}
