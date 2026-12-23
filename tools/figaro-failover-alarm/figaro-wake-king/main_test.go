package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The figaro of these tests. role, board and turns are files that a row
// writes; <route>.board is what a figaro asked on that route becomes.
const fakeFigaro = `#!/bin/sh
echo "figaro $*" >> "$W/calls"
[ ! -e "$W/hangs" ] || sleep 60
[ ! -e "$W/down" ] || exit 1
count() { n=$(cat "$W/n-$1" 2>/dev/null || echo 0); echo $((n + 1)) > "$W/n-$1"; echo "$n"; }
case "$1" in
list) echo "[{\"id\":\"0123\",\"state\":\"$(cat "$W/state")\"}]" ;;
queue) [ ! -e "$W/no-queue" ] || exit 1; echo '{"queue":[]}' ;;
form)
  case "$4" in
  @king) [ ! -e "$W/role-unread" ] || [ "$(count role)" = 0 ] || exit 1; cat "$W/role" ;;
  @*) echo '{"target-aria":"4567"}' ;;
  ask-*) cat "$W/${4#ask-}.board" ;;
  *) [ ! -e "$W/board-unread" ] || exit 1; cat "$W/board" ;;
  esac ;;
new)
  case "$7" in *system.provider*) route=own ;; *) route=$5 ;; esac
  [ -e "$W/$route.board" ] || exit 1; echo "{\"aria_id\":\"ask-$route\"}" ;;
kill) ;;
reroute) [ ! -e "$W/stuck" ] || exit 1; cp "$W/$5.board" "$W/board" ;;
send)
  [ ! -e "$W/no-send" ] || exit 1
  key=$(echo "$*" | sed 's/.*\[\(wk-[0-9-]*\)\].*/\1/'); sed "s/KEY/$key/" "$W/after" > "$W/turns"
  [ ! -e "$W/board-after" ] || cp "$W/board-after" "$W/board" ;;
show)
  case "$2" in
  ask-*) if [ -e "$W/${2#ask-}.silent" ]; then echo '{"parts":[{"inquiry":"x","sealed":false,"nodes":[]}]}'; else echo '{"parts":[{"inquiry":"x","sealed":true,"nodes":[{"type":"prose","markdown":"ready"}]}]}'; fi ;;
  *) [ ! -e "$W/no-show-him" ] || exit 1; cat "$W/turns" 2>/dev/null || echo '{"parts":[]}' ;;
  esac ;;
esac
`

const fakeSystemctl = `#!/bin/sh
echo "systemctl $*" >> "$W/calls"
case "$2" in
is-active) cat "$W/unit"; [ ! -e "$W/starts" ] || rm -f "$W/down" ;;
restart) [ ! -e "$W/comes-back" ] || rm -f "$W/down" ;;
esac
`

func TestWakeKing(t *testing.T) {
	raw, err := os.ReadFile("testdata/nights.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name  string            `json:"name"`
		Files map[string]string `json:"files"`
		Env   string            `json:"env"`
		Code  int               `json:"code"`
		Says  []string          `json:"says"`
		Calls []string          `json:"calls"`
		Not   []string          `json:"not_called"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("sed"); err != nil {
		t.Skip("no sed here")
	}
	for _, r := range rows {
		t.Run(r.Name, func(t *testing.T) {
			w := t.TempDir()
			r.Files["figaro"], r.Files["systemctl"] = fakeFigaro, fakeSystemctl
			for name, text := range r.Files {
				if err := os.WriteFile(filepath.Join(w, name), []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER"} {
				t.Setenv(name, "")
			}
			if r.Env != "" {
				t.Setenv(r.Env, "x")
			}
			t.Setenv("W", w)
			t.Setenv("XDG_RUNTIME_DIR", w)
			if _, held := r.Files["runs"]; held {
				unlock, err := lock()
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			limit := "10s"
			if _, hangs := r.Files["hangs"]; hangs {
				limit = "50ms"
			}
			var out bytes.Buffer
			code := cli([]string{"--king", "@king", "--routes", "first,second", "--tell", "@edge,@lead", "--pause", "2ms", "--limit", limit}, names{filepath.Join(w, "figaro"), filepath.Join(w, "systemctl")}, &out)
			calls, _ := os.ReadFile(filepath.Join(w, "calls"))
			if code != r.Code {
				t.Errorf("exit %d, want %d", code, r.Code)
			}
			rest := out.String()
			for _, says := range r.Says {
				_, after, ok := strings.Cut(rest, says)
				if !ok {
					t.Errorf("no %q in what is left: %q", says, rest)
				}
				rest = after
			}
			for _, c := range r.Calls {
				if !strings.Contains(string(calls), c) {
					t.Errorf("never called %q", c)
				}
			}
			for _, c := range r.Not {
				if strings.Contains(string(calls), c) {
					t.Errorf("called %q", c)
				}
			}
			if t.Failed() {
				t.Logf("said:\n%s\ncalled:\n%s", &out, calls)
			}
			if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) < 2 && len(r.Says) > 1 {
				t.Errorf("one line only: %q", lines)
			}
		})
	}
}

func TestNotSetUp(t *testing.T) {
	for _, name := range []string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER"} {
		t.Setenv(name, "")
	}
	var out bytes.Buffer
	if code := cli([]string{"--king", "@king"}, names{"/nonexistent/figaro", "/nonexistent/systemctl"}, &out); code != 2 || !strings.Contains(out.String(), "not set up right") {
		t.Errorf("%d %q", code, &out)
	}
}

func TestMain(m *testing.M) {
	behindTheWall()
	os.Exit(m.Run())
}
