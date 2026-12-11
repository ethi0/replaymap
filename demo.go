package main

import (
	"context"
	"hash/fnv"
	"math/rand/v2"
	"time"
)

// Demo is made-up traffic along the declared dependencies, enabled with -demo.
type Demo struct {
	cfg  *Config
	down map[string]int // node → frames it stays down for
	lost map[string]int // node → replicas currently missing
}

func NewDemo(cfg *Config) *Demo {
	return &Demo{cfg: cfg, down: map[string]int{}, lost: map[string]int{}}
}

func (d *Demo) Tick(_ context.Context, _ time.Time) (map[string]NodeState, []Edge) {
	for id, left := range d.down {
		if left <= 1 {
			delete(d.down, id)
			delete(d.lost, id)
		} else {
			d.down[id] = left - 1
		}
	}
	if len(d.cfg.Nodes) > 0 && rand.IntN(25) == 0 {
		n := d.cfg.Nodes[rand.IntN(len(d.cfg.Nodes))]
		if n.Kind != "external" && d.down[n.ID] == 0 {
			d.down[n.ID] = 6 + rand.IntN(12)
			d.lost[n.ID] = 1 + rand.IntN(n.Replicas) // from one replica to all of them
		}
	}
	nodes := map[string]NodeState{}
	dead := map[string]bool{}
	for _, n := range d.cfg.Nodes {
		if n.Kind == "external" {
			continue
		}
		up := n.Replicas - d.lost[n.ID]
		nodes[n.ID] = NodeState{Up: up, Want: n.Replicas}
		dead[n.ID] = up == 0
	}
	acc := map[[2]string]*Edge{}
	for _, n := range d.cfg.Nodes {
		if dead[n.ID] {
			continue
		}
		for _, to := range n.Needs {
			// Each dependency has its own steady pace.
			h := fnv.New32a()
			h.Write([]byte(n.ID + ">" + to))
			pace := float64(h.Sum32()%100) / 100
			if rand.Float64() > 0.08+pace*0.9 {
				continue
			}
			calls := int64(1 + rand.IntN(1+int(pace*20)))
			add(acc, n.ID, to, calls, dead[to] || rand.IntN(200) == 0)
			// A steady base latency per dependency, with an occasional slow frame.
			us := int64(200 + h.Sum32()%40_000)
			if rand.IntN(40) == 0 {
				us *= int64(5 + rand.IntN(30))
			}
			edge(acc, n.ID, to).US = us
		}
	}
	return nodes, d.cfg.finish(acc)
}
