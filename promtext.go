package main

import (
	"bytes"
	"strconv"
	"strings"
)

// sample is one line of the Prometheus text format: name{labels} value.
type sample struct {
	key    string // name{labels} as in the response body
	name   string
	labels map[string]string
	value  float64
}

// parseSamples reads only the wanted series from a /metrics body.
func parseSamples(body []byte, want map[string]bool) []sample {
	var out []sample
	for len(body) > 0 {
		var line []byte
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			line, body = body, nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		end := bytes.IndexAny(line, "{ ")
		if end <= 0 || !want[string(line[:end])] {
			continue
		}
		s := sample{name: string(line[:end])}
		rest := line[end:]
		if rest[0] == '{' {
			n, labels, ok := parseLabels(rest)
			if !ok {
				continue
			}
			s.labels, s.key, rest = labels, string(line[:end+n]), rest[n:]
		} else {
			s.key = s.name
		}
		fields := strings.Fields(string(rest))
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || v != v { // NaN
			continue
		}
		s.value = v
		out = append(out, s)
	}
	return out
}

// parseLabels parses {a="x",b="y"} and returns the length of the block including the braces.
func parseLabels(b []byte) (int, map[string]string, bool) {
	labels := map[string]string{}
	i := 1
	for {
		for i < len(b) && (b[i] == ' ' || b[i] == ',') {
			i++
		}
		if i >= len(b) {
			return 0, nil, false
		}
		if b[i] == '}' {
			return i + 1, labels, true
		}
		eq := bytes.IndexByte(b[i:], '=')
		if eq < 0 || i+eq+1 >= len(b) || b[i+eq+1] != '"' {
			return 0, nil, false
		}
		name := strings.TrimSpace(string(b[i : i+eq]))
		i += eq + 2
		var val strings.Builder
		for {
			if i >= len(b) {
				return 0, nil, false
			}
			c := b[i]
			if c == '"' {
				i++
				break
			}
			if c == '\\' && i+1 < len(b) {
				i++
				switch b[i] {
				case 'n':
					c = '\n'
				default:
					c = b[i]
				}
			}
			val.WriteByte(c)
			i++
		}
		labels[name] = val.String()
	}
}
