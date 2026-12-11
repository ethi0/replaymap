package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Discover turns the ends of calls that match no node into nodes, so a map can start from rules alone.
type Discover struct {
	// Targets is a label of Prometheus targets ("job"): a discovered node whose id equals a value of that
	// label gets its replicas from those targets. Needs the prometheus section.
	Targets string `yaml:"targets"`
	Limit   int    `yaml:"limit"` // most nodes to discover; protects from a label with unbounded values. Default 200
}

// foundNode is how a discovered node is kept on disk between restarts.
type foundNode struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Tier int    `json:"tier"`
	Seen int64  `json:"seen"` // unix ms when a series naming it was last read
}

func validID(id string) bool {
	if id == "" || len(id) > 80 || strings.HasPrefix(id, "$") {
		return false
	}
	for _, r := range id {
		if r < ' ' || r == '>' || r == 0x7f {
			return false
		}
	}
	return true
}

// discover makes a node for a call end that matches none; false when discovery is off or refuses the value.
func (c *Config) discover(id string, now time.Time) bool {
	if c.Discover == nil || !validID(id) {
		return false
	}
	if len(c.found) >= c.Discover.Limit {
		stats.dropped.Add(1)
		if !c.full {
			c.full = true
			log.Printf("discover: the limit of %d nodes is reached, new call ends are dropped (is a label unbounded?)", c.Discover.Limit)
		}
		return false
	}
	n := &Node{ID: id, Title: id, Kind: "external", Replicas: 1, found: true, seen: now.UnixMilli()}
	c.found = append(c.found, n)
	c.byID[id] = n
	c.dirty = true
	return true
}

// all lists the nodes of the config followed by the discovered ones, sorted by id.
func (c *Config) all() []*Node {
	out := make([]*Node, 0, len(c.Nodes)+len(c.found))
	for i := range c.Nodes {
		out = append(out, &c.Nodes[i])
	}
	sort.Slice(c.found, func(i, j int) bool { return c.found[i].ID < c.found[j].ID })
	return append(out, c.found...)
}

// placeFound gives discovered nodes their columns: one to the right of whoever calls them.
// Nodes from the config keep theirs.
func (c *Config) placeFound(links map[[2]string]bool) {
	if len(c.found) == 0 {
		return
	}
	preds, succs := map[string][]string{}, map[string][]string{}
	for l := range links {
		if c.byID[l[0]] != nil && c.byID[l[1]] != nil {
			preds[l[1]] = append(preds[l[1]], l[0])
			succs[l[0]] = append(succs[l[0]], l[1])
		}
	}
	for _, list := range preds {
		sort.Strings(list)
	}
	const visiting, done = 1, 2
	state := map[string]int{}
	tier := map[string]int{}
	var place func(id string) (int, bool)
	place = func(id string) (int, bool) {
		n := c.byID[id]
		if !n.found {
			return n.Tier, true
		}
		switch state[id] {
		case done:
			return tier[id], true
		case visiting:
			return 0, false // a loop: this caller does not count
		}
		state[id] = visiting
		t, placed := 0, false
		for _, p := range preds[id] {
			if pt, ok := place(p); ok && (!placed || pt+1 > t) {
				t, placed = pt+1, true
			}
		}
		if !placed {
			// Nobody calls it: one column to the left of the leftmost config node it calls.
			for _, s := range succs[id] {
				if sn := c.byID[s]; !sn.found && (!placed || sn.Tier-1 < t) {
					t, placed = sn.Tier-1, true
				}
			}
		}
		state[id], tier[id] = done, t
		return t, true
	}
	for _, n := range c.found {
		if t, _ := place(n.ID); t != n.Tier {
			n.Tier, c.dirty = t, true
		}
	}
}

// loadFound restores discovered nodes; those not seen for longer than keep are left out.
func (c *Config) loadFound(dir string, keep time.Duration, now time.Time) {
	if c.Discover == nil {
		return
	}
	raw, err := os.ReadFile(filepath.Join(dir, "discovered.json"))
	if err != nil {
		return
	}
	var list []foundNode
	if err := json.Unmarshal(raw, &list); err != nil {
		log.Printf("discovered.json: %v", err)
		return
	}
	for _, f := range list {
		if c.byID[f.ID] != nil || now.UnixMilli()-f.Seen > keep.Milliseconds() || !c.discover(f.ID, now) {
			continue
		}
		n := c.byID[f.ID]
		n.Tier, n.seen = f.Tier, f.Seen
	}
	c.dirty = false
}

// saveFound writes discovered nodes next to the history and drops the ones nobody has called for longer than keep.
func (c *Config) saveFound(dir string, keep time.Duration, now time.Time) error {
	kept := c.found[:0]
	list := make([]foundNode, 0, len(c.found))
	for _, n := range c.found {
		if now.UnixMilli()-n.seen > keep.Milliseconds() {
			delete(c.byID, n.ID)
			c.dirty = true
			continue
		}
		kept = append(kept, n)
		list = append(list, foundNode{n.ID, n.Kind, n.Tier, n.seen})
	}
	c.found = kept
	c.full = false
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "discovered.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("discovered nodes: %w", err)
	}
	return os.Rename(tmp, filepath.Join(dir, "discovered.json"))
}
