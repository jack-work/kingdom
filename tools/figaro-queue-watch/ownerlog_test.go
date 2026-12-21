package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type ownerLogFixture struct {
	Entry   string                     `json:"entry"`
	Patches map[string]json.RawMessage `json:"patches"`
	Cases   []struct {
		Name string   `json:"name"`
		Log  []string `json:"log"`
		Want struct {
			First string   `json:"first"`
			Known bool     `json:"known"`
			Later []string `json:"later"`
		} `json:"want"`
	} `json:"cases"`
}

func TestOwnerHistoryReadsFigarosFormLog(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "ownerlog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f ownerLogFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	readers := []struct {
		name string
		by   map[string]any
	}{
		{"owner", map[string]any{"principal": "user:1000", "aria": "0123456789abcdef0123456789abcdef", "roles": []map[string]string{{"id": "@11111111", "name": "pilot"}}}},
		{"restricted reader, writer aria and roles hidden", map[string]any{"principal": "user:1000"}},
	}
	for _, c := range f.Cases {
		for _, r := range readers {
			t.Run(c.Name+"/"+r.name, func(t *testing.T) {
				var log []byte
				for i, name := range c.Log {
					p, ok := f.Patches[name]
					if !ok {
						t.Fatalf("no patch %q", name)
					}
					line, _ := json.Marshal(map[string]any{"version": i + 1, "at": "2026-12-20T19:00:00Z", "by": r.by, "patch": p})
					log = append(append(log, line...), '\n')
				}
				h, err := ownerHistoryOf(log, f.Entry)
				if err != nil {
					t.Fatal(err)
				}
				if h.first != c.Want.First || h.known != c.Want.Known || !slices.Equal(h.later, c.Want.Later) {
					t.Fatalf("got %+v, want %+v", h, c.Want)
				}
			})
		}
	}
	if _, err := ownerHistoryOf([]byte("{not json\n"), f.Entry); err == nil {
		t.Fatal("a log line that is not JSON must fail the read")
	}
}

func TestOwnerLogLinesReadBack(t *testing.T) {
	h, err := ownerHistoryOf(ownerLogLines("order", []string{"@11111111", "@33333333", "", "@22222222"}), "order")
	if err != nil || h.first != "@11111111" || !h.known || !slices.Equal(h.later, []string{"@33333333", "", "@22222222"}) {
		t.Fatalf("got %+v %v", h, err)
	}
	h, err = ownerHistoryOf(ownerLogLines("order", []string{"@11111111"}), "order")
	if err != nil || h.first != "@11111111" || !h.known || h.later != nil {
		t.Fatalf("got %+v %v", h, err)
	}
}

func ownerLogLines(entry string, owners []string) []byte {
	var out []byte
	prev := ""
	for i, o := range owners {
		leaf := map[string]any{}
		switch {
		case o == "":
			leaf["Delete"] = map[string]any{"owner": prev}
		case prev == "":
			leaf["Set"] = map[string]any{"owner": o}
		default:
			leaf["Update"] = map[string]any{"owner": map[string]any{"scalar": map[string]any{"Before": prev, "After": o}}}
		}
		patch := map[string]any{"object": map[string]any{"Update": map[string]any{"queue": map[string]any{"object": map[string]any{
			"Update": map[string]any{entry: map[string]any{"object": leaf}}}}}}}
		line, _ := json.Marshal(map[string]any{"version": i + 1, "at": "2026-12-20T19:00:00Z", "by": map[string]any{"aria": "0123456789abcdef0123456789abcdef"}, "patch": patch})
		out = append(append(out, line...), '\n')
		prev = o
	}
	return out
}
