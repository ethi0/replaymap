package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Frame carries node state changes and calls; a key frame (k) carries the full state and the known edges (s).
type Frame struct {
	T     int64                `json:"t"` // unix, ms
	Key   bool                 `json:"k,omitempty"`
	Nodes map[string]NodeState `json:"n,omitempty"`
	Edges []Edge               `json:"e,omitempty"`
	Seen  []Seen               `json:"s,omitempty"`
}

// Seen is a known edge: when it was last called and with what result.
type Seen struct {
	From, To string
	T        int64
	OK, Fail int64
	US       int64
}

// Edges are stored as short arrays: ["app","redis",14,0], plus the latency in microseconds when known.
func (e Edge) MarshalJSON() ([]byte, error) {
	a := []any{e.From, e.To, e.OK, e.Fail}
	if e.US > 0 {
		a = append(a, e.US)
	}
	return json.Marshal(a)
}
func (e *Edge) UnmarshalJSON(b []byte) error {
	var a []any
	if err := json.Unmarshal(b, &a); err != nil || len(a) < 4 || len(a) > 5 {
		return fmt.Errorf("edge: expected [from,to,ok,fail] or [from,to,ok,fail,us]")
	}
	e.From, _ = a[0].(string)
	e.To, _ = a[1].(string)
	e.OK, e.Fail = num(a[2]), num(a[3])
	if len(a) == 5 {
		e.US = num(a[4])
	}
	return nil
}
func (s Seen) MarshalJSON() ([]byte, error) {
	a := []any{s.From, s.To, s.T, s.OK, s.Fail}
	if s.US > 0 {
		a = append(a, s.US)
	}
	return json.Marshal(a)
}
func (s *Seen) UnmarshalJSON(b []byte) error {
	var a []any
	if err := json.Unmarshal(b, &a); err != nil || len(a) < 5 || len(a) > 6 {
		return fmt.Errorf("edge: expected [from,to,t,ok,fail] or [from,to,t,ok,fail,us]")
	}
	s.From, _ = a[0].(string)
	s.To, _ = a[1].(string)
	s.T, s.OK, s.Fail = num(a[2]), num(a[3]), num(a[4])
	if len(a) == 6 {
		s.US = num(a[5])
	}
	return nil
}
func num(v any) int64 { f, _ := v.(float64); return int64(f) }

// State is what the graph shows at a given moment.
type State struct {
	Nodes map[string]NodeState
	Seen  map[[2]string]Seen
}

func newState() *State { return &State{Nodes: map[string]NodeState{}, Seen: map[[2]string]Seen{}} }

func (s *State) Apply(f Frame) {
	if f.Key {
		s.Nodes, s.Seen = map[string]NodeState{}, map[[2]string]Seen{}
		for _, e := range f.Seen {
			s.Seen[[2]string{e.From, e.To}] = e
		}
	}
	for id, n := range f.Nodes {
		s.Nodes[id] = n
	}
	for _, e := range f.Edges {
		s.Seen[[2]string{e.From, e.To}] = Seen{e.From, e.To, f.T, e.OK, e.Fail, e.US}
	}
}

func (s *State) seenList() []Seen {
	out := make([]Seen, 0, len(s.Seen))
	for _, e := range s.Seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}

func (s *State) nodesCopy() map[string]NodeState {
	out := make(map[string]NodeState, len(s.Nodes))
	for id, n := range s.Nodes {
		out[id] = n
	}
	return out
}

// keyOf turns a frame into a key frame: the state before it plus the frame itself.
func (s *State) keyOf(f Frame) Frame {
	if f.Key {
		return f
	}
	k := Frame{T: f.T, Key: true, Nodes: s.nodesCopy(), Seen: s.seenList(), Edges: f.Edges}
	for id, n := range f.Nodes {
		k.Nodes[id] = n
	}
	return k
}

const (
	segLayout = "20060102-15" // one segment per UTC hour
	keyEvery  = 60            // frames between key frames
	maxFrames = 3000          // most frames one history request returns
)

// Store is the history on disk: one JSON-lines file per hour, gzipped when closed, removed after retention.
type Store struct {
	dir       string
	retention time.Duration
	forget    time.Duration // an edge without calls for this long leaves the graph

	mu       sync.Mutex
	st       *State
	f        *os.File
	seg      string
	sinceKey int
	last     Frame // the newest frame of this process; zero before the first one
}

func OpenStore(dir string, retention, forget time.Duration) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, retention: retention, forget: forget, st: newState()}
	// Replay the last segment so known edges survive a restart.
	if segs := s.segments(); len(segs) > 0 {
		s.scan(segs[len(segs)-1], func(f Frame) bool { s.st.Apply(f); return true })
	}
	return s, nil
}

// Append writes a frame and returns it as written.
func (s *Store) Append(now time.Time, nodes map[string]NodeState, edges []Edge) (Frame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seg := now.UTC().Format(segLayout)
	fr := Frame{T: now.UnixMilli(), Edges: edges}
	// The frame is built and the state moves on whether or not the disk takes it: the live stream must not
	// depend on the history. Without a file every frame is a key frame, so a page that opens gets the state.
	var fileErr error
	if s.f == nil || seg != s.seg {
		fileErr = s.rotate(seg, now)
		fr.Key = true
	}
	if fr.Key || s.sinceKey >= keyEvery {
		for k, e := range s.st.Seen {
			if now.UnixMilli()-e.T > s.forget.Milliseconds() {
				delete(s.st.Seen, k)
			}
		}
		fr.Key, fr.Nodes, fr.Seen, s.sinceKey = true, nodes, s.st.seenList(), 0
	} else {
		for id, n := range nodes {
			if old, ok := s.st.Nodes[id]; !ok || old != n {
				if fr.Nodes == nil {
					fr.Nodes = map[string]NodeState{}
				}
				fr.Nodes[id] = n
			}
		}
		s.sinceKey++
	}
	s.st.Apply(fr)
	s.last = fr
	if fileErr != nil {
		return fr, fileErr
	}
	line, err := json.Marshal(fr)
	if err != nil {
		return fr, err
	}
	_, err = s.f.Write(append(line, '\n'))
	return fr, err
}

// Key returns the newest frame as a key frame, for a stream client that has not seen the frames before it;
// false before the first frame.
func (s *Store) Key() (Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.T == 0 {
		return Frame{}, false
	}
	return Frame{T: s.last.T, Key: true, Nodes: s.st.nodesCopy(), Seen: s.st.seenList(), Edges: s.last.Edges}, true
}

func (s *Store) rotate(seg string, now time.Time) error {
	prev := s.seg
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	f, err := os.OpenFile(filepath.Join(s.dir, seg+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	s.f, s.seg = f, seg
	oldest := now.Add(-s.retention).UTC().Format(segLayout)
	for _, name := range s.segments() {
		if name < oldest {
			os.Remove(filepath.Join(s.dir, name+".jsonl"))
			os.Remove(filepath.Join(s.dir, name+".jsonl.gz"))
		}
	}
	if prev != "" && prev != seg {
		go s.compress(prev)
	}
	return nil
}

func (s *Store) compress(seg string) {
	src := filepath.Join(s.dir, seg+".jsonl")
	in, err := os.Open(src)
	if err != nil {
		return
	}
	defer in.Close()
	tmp := src + ".gz.tmp"
	out, err := os.Create(tmp)
	if err != nil {
		log.Printf("compress %s: %v", seg, err)
		return
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	if e := zw.Close(); err == nil {
		err = e
	}
	if e := out.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, src+".gz")
	}
	if err != nil {
		os.Remove(tmp)
		log.Printf("compress %s: %v", seg, err)
		return
	}
	os.Remove(src)
}

// segments returns segment names in time order.
func (s *Store) segments() []string {
	entries, _ := os.ReadDir(s.dir)
	set := map[string]bool{}
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".gz"), ".jsonl")
		if _, err := time.Parse(segLayout, name); err == nil && name != e.Name() {
			set[name] = true
		}
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// scan reads a segment's frames while fn returns true; false means fn stopped it.
func (s *Store) scan(seg string, fn func(Frame) bool) bool {
	var r io.Reader
	if f, err := os.Open(filepath.Join(s.dir, seg+".jsonl")); err == nil {
		defer f.Close()
		r = f
	} else if f, err := os.Open(filepath.Join(s.dir, seg+".jsonl.gz")); err == nil {
		defer f.Close()
		zr, err := gzip.NewReader(f)
		if err != nil {
			return true
		}
		defer zr.Close()
		r = zr
	} else {
		return true
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var f Frame
		if json.Unmarshal(sc.Bytes(), &f) != nil || f.T == 0 {
			continue // a half-written last line
		}
		if !fn(f) {
			return false
		}
	}
	return true
}

// Query returns the frames of [from, to] (ms), merged into intervals of step ms when step > 0.
// The step grows to stay within maxFrames; the step used is the second result.
func (s *Store) Query(from, to, step, tick int64) ([]Frame, int64) {
	if need := (to - from) / maxFrames; max(step, tick) < need {
		step = (need/tick + 1) * tick
	}
	if step <= tick {
		step = 0
	}
	first := time.UnixMilli(from).UTC().Format(segLayout)
	last := time.UnixMilli(to).UTC().Format(segLayout)

	var (
		out []Frame
		st  = newState()
		cur *Frame
		acc map[[2]string]*Edge
	)
	flush := func() {
		if cur == nil {
			return
		}
		for _, e := range acc {
			cur.Edges = append(cur.Edges, *e)
		}
		sort.Slice(cur.Edges, func(i, j int) bool {
			a, b := cur.Edges[i], cur.Edges[j]
			return a.From < b.From || (a.From == b.From && a.To < b.To)
		})
		out = append(out, *cur)
		cur = nil
	}
	for _, seg := range s.segments() {
		if seg < first || seg > last {
			continue
		}
		done := !s.scan(seg, func(f Frame) bool {
			switch {
			case f.T > to:
				return false
			case f.T < from:
				st.Apply(f)
			case step == 0:
				if len(out) == 0 {
					f = st.keyOf(f)
				}
				out = append(out, f)
				st.Apply(f)
			default:
				b := f.T - f.T%step
				if cur == nil || cur.T != b {
					flush()
					seen := st.seenList()
					st.Apply(f)
					cur, acc = &Frame{T: b, Nodes: st.nodesCopy()}, map[[2]string]*Edge{}
					if len(out) == 0 {
						cur.Key, cur.Seen = true, seen
					}
				} else {
					st.Apply(f)
					for id, n := range f.Nodes {
						if old, ok := cur.Nodes[id]; ok {
							n = worse(old, n)
						}
						cur.Nodes[id] = n
					}
				}
				for _, e := range f.Edges {
					add(acc, e.From, e.To, e.OK, false)
					add(acc, e.From, e.To, e.Fail, true)
					m := edge(acc, e.From, e.To)
					m.US = max(m.US, e.US)
				}
			}
			return len(out) < maxFrames
		})
		if done {
			break
		}
	}
	flush()
	return out, step
}
