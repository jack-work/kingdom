package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type ownerHistory struct {
	first string
	known bool
	later []string
}

type logPatch struct {
	Object *struct {
		Set    map[string]json.RawMessage `json:"Set"`
		Delete map[string]json.RawMessage `json:"Delete"`
		Update map[string]logPatch        `json:"Update"`
	} `json:"object"`
	Scalar *struct {
		After json.RawMessage `json:"After"`
	} `json:"scalar"`
}

func ownerKey(entry string) string { return "queue." + entry + ".owner" }

func ownerHistoryOf(raw []byte, entry string) (ownerHistory, error) {
	var h ownerHistory
	path := []string{"queue", entry, "owner"}
	seen := 0
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Patch logPatch `json:"patch"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			return ownerHistory{}, fmt.Errorf("owner log: %w", err)
		}
		op, value, found := ownerChange(rec.Patch, path)
		if !found {
			continue
		}
		var owner string
		if op != "delete" && json.Unmarshal(value, &owner) != nil {
			owner = "(not a string)"
		}
		seen++
		switch {
		case seen > 1:
			h.later = append(h.later, owner)
		case op == "set" && owner != "":
			h.first, h.known = owner, true
		}
	}
	if err := sc.Err(); err != nil {
		return ownerHistory{}, fmt.Errorf("owner log: %w", err)
	}
	return h, nil
}

func ownerChange(p logPatch, path []string) (string, json.RawMessage, bool) {
	if p.Object == nil || len(path) == 0 {
		return "", nil, false
	}
	for k, v := range p.Object.Set {
		if slices.Equal(strings.Split(k, "."), path) {
			return "set", v, true
		}
	}
	for k, v := range p.Object.Delete {
		if slices.Equal(strings.Split(k, "."), path) {
			return "delete", v, true
		}
	}
	for k, c := range p.Object.Update {
		segs := strings.Split(k, ".")
		switch {
		case slices.Equal(segs, path):
			if c.Scalar != nil {
				return "update", c.Scalar.After, true
			}
			return "update", nil, true
		case len(segs) < len(path) && slices.Equal(segs, path[:len(segs)]):
			if op, v, ok := ownerChange(c, path[len(segs):]); ok {
				return op, v, true
			}
		}
	}
	return "", nil, false
}
