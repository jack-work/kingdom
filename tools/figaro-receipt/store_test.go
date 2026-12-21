package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
)

type storeFaults struct {
	Stale        int          `json:"stale"`
	LandThenFail int          `json:"land_then_fail"`
	Lose         string       `json:"lose"`
	Unchanged    bool         `json:"unchanged"`
	Interleave   *interleaved `json:"interleave"`
	ForeignWrite *foreign     `json:"foreign_write_after_set"`
}

type foreign struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

type interleaved struct {
	Writer string   `json:"writer"`
	Args   []string `json:"args"`
}

type memForm struct {
	mu     sync.Mutex
	ID     string         `json:"id"`
	Ver    uint64         `json:"version"`
	Form   map[string]any `json:"form"`
	Faults storeFaults    `json:"faults"`
	Sets   []string       `json:"sets"`

	beforeFirstSet func()
	foreignArmed   bool
}

func (m *memForm) Version(_ context.Context, form string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if form != m.ID {
		return 0, fmt.Errorf("figaro form: no form %s", form)
	}
	return m.Ver, nil
}

func (m *memForm) Show(_ context.Context, form string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if form != m.ID {
		return nil, fmt.Errorf("figaro form: no form %s", form)
	}
	if w := m.Faults.ForeignWrite; w != nil && m.foreignArmed {
		m.Faults.ForeignWrite, m.foreignArmed = nil, false
		walk(m.Form, []string{"queue", "clock-watch"}).(map[string]any)[w.Key] = w.Value
		m.Ver++
	}
	return json.Marshal(m.Form)
}

func (m *memForm) Set(_ context.Context, form string, ifVersion uint64, key string, value []byte) (setAnswer, error) {
	if hook := m.beforeFirstSet; hook != nil {
		m.beforeFirstSet = nil
		hook()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Sets = append(m.Sets, key)
	if form != m.ID {
		return setAnswer{}, fmt.Errorf("figaro set: no form %s", form)
	}
	if m.Faults.Stale > 0 {
		m.Faults.Stale--
		m.Ver++
	}
	if ifVersion != m.Ver {
		return setAnswer{}, fmt.Errorf("figaro set: form moved: at version %d, not %d: re-read and retry", m.Ver, ifVersion)
	}
	if m.Faults.Unchanged {
		return setAnswer{version: m.Ver, unchanged: true}, nil
	}
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return setAnswer{}, fmt.Errorf("figaro set: bad value")
	}
	before, _ := json.Marshal(m.Form)
	path := strings.Split(key, ".")
	setPath(m.Form, path, v)
	if m.Faults.Lose != "" {
		if entry, ok := walk(m.Form, path).(map[string]any); ok {
			delete(entry, m.Faults.Lose)
		}
	}
	after, _ := json.Marshal(m.Form)
	if string(before) == string(after) {
		return setAnswer{version: m.Ver, unchanged: true}, nil
	}
	m.Ver++
	m.foreignArmed = true
	if m.Faults.LandThenFail > 0 {
		m.Faults.LandThenFail--
		return setAnswer{}, fmt.Errorf("figaro set: connection reset")
	}
	return setAnswer{version: m.Ver}, nil
}

func setPath(root map[string]any, path []string, v any) {
	node := root
	for _, p := range path[:len(path)-1] {
		next, ok := node[p]
		if !ok {
			next = map[string]any{}
			node[p] = next
		}
		m, ok := next.(map[string]any)
		if !ok {
			return
		}
		node = m
	}
	last := path[len(path)-1]
	node[last] = merge(node[last], v)
}

func merge(dst, src any) any {
	s, srcObj := src.(map[string]any)
	if !srcObj {
		return src
	}
	if dst == nil {
		return s
	}
	d, dstObj := dst.(map[string]any)
	if !dstObj {
		return dst
	}
	out := maps.Clone(d)
	for k, v := range s {
		out[k] = merge(out[k], v)
	}
	return out
}

func walk(node any, path []string) any {
	for _, p := range path {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node = m[p]
	}
	return node
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	var u, v any
	json.Unmarshal(x, &u)
	json.Unmarshal(y, &v)
	return reflect.DeepEqual(u, v)
}
