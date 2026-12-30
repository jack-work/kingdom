package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecondRunLeavesAtTheLock(t *testing.T) {
	w := newWorld(t, nil)
	unlock, err := lock(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	var logs bytes.Buffer
	if code := runOnce(testConfig(), options{act: true}, w.dir, w, time.Now, log.New(&logs, "", 0)); code != exitClean || !strings.Contains(logs.String(), "another run") {
		t.Fatalf("exit %d, log %q", code, &logs)
	}
	if len(w.reads) > 0 {
		t.Fatal("the second run read figaro")
	}
}

func TestNoMoveWithoutALedgerOnDisk(t *testing.T) {
	w := newWorld(t, loadFixture(t).Texts)
	w.apply(t, map[string]seatChange{"Lead": {Fails: "held"}})
	if err := writeJSON(filepath.Join(w.dir, ledgerFile), newLedger()); err != nil {
		t.Fatal(err)
	}
	w.change.OnRecheck = map[string]seatChange{"Lead": {}}
	readOnly := func() time.Time { os.Chmod(w.dir, 0o500); return w.now }
	defer os.Chmod(w.dir, 0o700)
	w.reads = map[string]int{}
	if code := runOnce(testConfig(), options{act: true, ask: true, texts: textNames()}, w.dir, w, readOnly, log.New(io.Discard, "", 0)); code != exitFault || len(w.moved)+len(w.sent) > 0 {
		t.Fatalf("exit %d, moved %v, sent %v", code, w.moved, w.sent)
	}
}

func TestAQuietRunLeavesTheLedgerFileAlone(t *testing.T) {
	w := newWorld(t, loadFixture(t).Texts)
	w.apply(t, map[string]seatChange{"Lead": {Fails: "held"}, "Knight": {Fails: "rou2: HTTP 502: error code: 502"}})
	path := filepath.Join(w.dir, ledgerFile)
	if err := writeJSON(path, newLedger()); err != nil {
		t.Fatal(err)
	}
	var files []os.FileInfo
	for range 3 {
		w.reads = map[string]int{}
		if code := runOnce(testConfig(), options{act: true, texts: textNames()}, w.dir, w, func() time.Time { return w.now }, log.New(io.Discard, "", 0)); code != exitClean {
			t.Fatal(code)
		}
		w.now = w.now.Add(2 * time.Minute)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, info)
	}
	if !os.SameFile(files[1], files[2]) {
		t.Error("a run that changed nothing wrote the ledger again")
	}
}

func TestSeatsFile(t *testing.T) {
	good := `{"king":"@90000001","routes":["opus56-ant","default-copilot"],"seats":[{"name":"King","form":"@90000001"},{"name":"Edge","form":"@90000005000000000000000000000000","quiet":true,"tell":["@90000006000000000000000000000000"]}]}`
	for _, r := range []struct {
		name, text string
		ok         bool
	}{
		{"as the kingdom writes it", good, true},
		{"the King is not first", strings.Replace(good, `"king":"@90000001"`, `"king":"@90000005000000000000000000000000"`, 1), false},
		{"a route without a name", strings.Replace(good, "default-copilot", "", 1), false},
		{"no routes", strings.Replace(good, `["opus56-ant","default-copilot"]`, "[]", 1), false},
		{"one target, as it was", strings.Replace(good, `"routes":["opus56-ant","default-copilot"]`, `"outfit":"default-copilot","provider":"copilot"`, 1), false},
		{"a role by name", strings.Replace(good, `"form":"@90000005000000000000000000000000"`, `"form":"@Edge"`, 1), false},
		{"a seat twice", strings.Replace(good, "@90000005000000000000000000000000", "@90000001", 1), false},
		{"an unknown key", strings.Replace(good, `"quiet"`, `"silent"`, 1), false},
		{"second readers", strings.Replace(good, `"seats"`, `"second_readers":["@90000006000000000000000000000000"],"seats"`, 1), true},
		{"the King as his own second reader", strings.Replace(good, `"seats"`, `"second_readers":["@90000001"],"seats"`, 1), false},
		{"a second reader by name", strings.Replace(good, `"seats"`, `"second_readers":["Edge"],"seats"`, 1), false},
		{"the alarm's state", strings.Replace(good, `"seats"`, `"alarm_state":"/s/alarm.json","seats"`, 1), true},
		{"the alarm's state by a short path", strings.Replace(good, `"seats"`, `"alarm_state":"alarm.json","seats"`, 1), false},
		{"no seats", `{"king":"","routes":["o"],"seats":[]}`, false},
		{"not JSON", `seats`, false},
	} {
		path := filepath.Join(t.TempDir(), "seats.json")
		os.WriteFile(path, []byte(r.text), 0o600)
		if _, err := loadConfig(path); (err == nil) != r.ok {
			t.Errorf("%s: %v", r.name, err)
		}
	}
}

func TestVerbs(t *testing.T) {
	dir := t.TempDir()
	call := func(args ...string) (int, string) {
		var out bytes.Buffer
		return run(args, "/nonexistent/figaro", &out, &out), out.String()
	}
	clean := time.Now()
	write := func(st status) {
		if err := writeJSON(filepath.Join(dir, statusFile), st); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []struct {
		name string
		do   func()
		args []string
		code int
		has  string
	}{
		{"no verb", nil, nil, exitUsage, "Usage"},
		{"unknown verb", nil, []string{"move"}, exitUsage, "no verb"},
		{"help", nil, []string{"--help"}, exitClean, "Usage"},
		{"unknown text name", nil, []string{"run", "--texts", "held,nope"}, exitUsage, "nope"},
		{"no seats file", nil, []string{"run", "--state", dir}, exitFault, "seats"},
		{"status before any run", nil, []string{"status", "--state", dir}, exitFault, "no run"},
		{"status, clean", func() {
			write(status{Mode: "act", CleanAt: clean, AttemptedAt: clean, Seats: []seatStatus{{Name: "Lead", Verdict: "well"}}})
		}, []string{"status", "--state", dir}, exitClean, "well"},
		{"status, a line waits", func() {
			write(status{Mode: "act", CleanAt: clean, LinesWaiting: 1, OldestLine: clean.Add(-9 * time.Minute)})
		}, []string{"status", "--state", dir}, exitClean, "the oldest line waits since"},
		{"status, a line waits too long", func() {
			write(status{Mode: "act", CleanAt: clean, LinesWaiting: 1, OldestLine: clean.Add(-11 * time.Minute)})
		}, []string{"status", "--state", dir}, exitFault, "the oldest line waits since"},
		{"pause", nil, []string{"pause", "--state", dir, "a", "drill"}, exitClean, "paused"},
		{"status, paused", nil, []string{"status", "--state", dir}, exitFault, "a drill"},
		{"status, paused, JSON", nil, []string{"status", "-j", "--state", dir}, exitFault, `"paused": true`},
		{"resume", nil, []string{"resume", "--state", dir}, exitClean, "not paused"},
		{"resume twice", nil, []string{"resume", "--state", dir}, exitClean, "not paused"},
		{"status, silent", func() { write(status{Mode: "act", CleanAt: clean.Add(-11 * time.Minute)}) }, []string{"status", "--state", dir}, exitFault, "SILENT"},
		{"status, a clean run in the future", func() { write(status{Mode: "act", CleanAt: clean.Add(time.Hour)}) }, []string{"status", "--state", dir}, exitFault, "SILENT"},
		{"status, a dropped line", func() {
			write(status{Mode: "act", CleanAt: clean, Dropped: []dropped{{To: "aaaaaaa1", Why: "it is gone", At: clean}}})
		}, []string{"status", "--state", dir}, exitClean, "dropped a line to aaaaaaa1"},
		{"status, a dead seat without a route", func() { write(status{Mode: "act", CleanAt: clean, Stranded: clean}) }, []string{"status", "--state", dir}, exitFault, "STRANDED"},
		{"status, faulty", func() { write(status{Mode: "act", CleanAt: clean, Fault: "x broke"}) }, []string{"status", "--state", dir}, exitFault, "x broke"},
	} {
		if r.do != nil {
			r.do()
		}
		if code, out := call(r.args...); code != r.code || !strings.Contains(out, r.has) {
			t.Errorf("%s: exit %d, want %d, output %q, want %q", r.name, code, r.code, out, r.has)
		}
	}
}

func fakeCLI(t *testing.T, script string) cli {
	path := filepath.Join(t.TempDir(), "figaro")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(path).Run(); err != nil && !strings.Contains(err.Error(), "exit status") {
		t.Skip("cannot run a script here:", err)
	}
	return cli{bin: path}
}

func TestCallsAreTheOwnersAndStartNoDaemon(t *testing.T) {
	t.Setenv("FIGARO_ARIA", "someone")
	t.Setenv(noSelfSpawn, "0")
	c := fakeCLI(t, `echo "[{\"id\":\"$1 aria=$FIGARO_ARIA caller=$FIGARO_CALLER spawn=$FIGARO_NO_SELF_SPAWN\"}]"`)
	got, err := c.Arias(context.Background())
	if _, ok := got["list aria= caller=figaro-seat-failover spawn=1"]; err != nil || !ok {
		t.Fatalf("%v %v", got, err)
	}
}

func TestAnEmptyListIsAFaultNotFifteenVacantRoles(t *testing.T) {
	if _, err := fakeCLI(t, "echo '[]'").Arias(context.Background()); err == nil {
		t.Fatal("an empty list passed")
	}
}

func TestARoleFormWithoutAHolderIsVacantNotAFault(t *testing.T) {
	for _, r := range []struct{ form, id string }{
		{`{"role-name":"Herald"}`, ""},
		{`{"target-aria":null}`, ""},
		{`{"Target-Aria":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"}`, ""},
		{`{"target-aria":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1","TARGET-ARIA":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"}`, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"},
	} {
		if id, err := fakeCLI(t, "echo '"+r.form+"'").Holder(context.Background(), "@90000008"); id != r.id || err != nil {
			t.Errorf("%s: %q %v, want %q", r.form, id, err, r.id)
		}
	}
	if _, err := fakeCLI(t, `echo '{"target-aria":7}'`).Holder(context.Background(), "@90000008"); err == nil {
		t.Error("a number passed for a holder")
	}
}

func TestTheFaultIsNotTheWarningBeforeIt(t *testing.T) {
	c := fakeCLI(t, "echo 'warning: otel init: open traces: read-only file system' >&2; echo 'error: reroute: no' >&2; exit 1")
	if err := c.Reroute(context.Background(), "a", "o"); err == nil || err.Error() != "figaro reroute: error: reroute: no" {
		t.Fatal(err)
	}
}

// Boards the daemon really wrote on Merlin on 2026-12-22, read from the test
// figaro of its own on figaro 0.104.4; only system.ttl was kept beside the route.
func TestRealBoards(t *testing.T) {
	for _, r := range []struct{ file, cause string }{
		{"board-token-expired.json", "expired"},
		{"board-signed-out.json", "signed-out"},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", r.file))
		if err != nil {
			t.Fatal(err)
		}
		b, err := parseBoard(raw)
		if err != nil {
			t.Fatal(err)
		}
		if c, ok := causeOf(*b.Failure, b.Provider, b.Model, textNames()); !ok || c.name != r.cause || b.TTL != "24h" {
			t.Errorf("%s: %+v %v, ttl %q", r.file, c, ok, b.TTL)
		}
	}
	raw, err := os.ReadFile("testdata/board-good-turn-after.json")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := parseBoard(raw); err != nil || b.Failure != nil {
		t.Errorf("after a good turn the daemon leaves an empty record: %+v %v", b.Failure, err)
	}
	b, err := parseBoard([]byte(`{"system":{"provider":"copilot","model":"m","ttl":0}}`))
	if err != nil || b.TTL != "0" || b.Failure != nil {
		t.Errorf("a numeric ttl: %+v %v", b, err)
	}
}

// What rou2's own code printed for each text, at the version Spain runs. rou2
// pins the same texts in its own tests, so a rewording goes red there first.
func TestTheTextsRou2Prints(t *testing.T) {
	var printed struct {
		Rou2  string            `json:"rou2"`
		Texts map[string]string `json:"texts"`
	}
	raw, err := os.ReadFile("testdata/rou2-0.32.2-texts.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &printed); err != nil {
		t.Fatal(err)
	}
	for _, c := range causes() {
		text := printed.Texts[c.name]
		got, ok := causeOf(failure{Category: categoryText, Reason: "rou2: " + text}, rou2Provider, "claude-opus-5-6@auto", []string{c.name})
		if !ok || got.name != c.name {
			t.Errorf("rou2 %s prints %q for %s, which matches %+v", printed.Rou2, text, c.name, got)
		}
	}
	if len(printed.Texts) != len(causes()) {
		t.Errorf("%d texts printed, %d matched", len(printed.Texts), len(causes()))
	}
}

func TestBoards(t *testing.T) {
	raw, err := os.ReadFile("testdata/boards.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name   string          `json:"name"`
		Board  json.RawMessage `json:"board"`
		Fault  string          `json:"fault"`
		Broken string          `json:"broken"`
		Failed bool            `json:"failed"`
		TTL    string          `json:"ttl"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		b, err := parseBoard(r.Board)
		if want := r.Fault + r.Broken; want != "" {
			refused := refusal("")
			if err == nil || errors.As(err, &refused) != (r.Fault != "") || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want a refusal: %v, with %q", r.Name, err, r.Fault != "", want)
			}
			for range 50 {
				if _, again := parseBoard(r.Board); again.Error() != err.Error() {
					t.Fatalf("%s: %v, then %v; a refusal is told once by its words", r.Name, err, again)
				}
			}
			continue
		}
		if err != nil || (b.Failure != nil) != r.Failed || b.TTL != r.TTL {
			t.Errorf("%s: failure %+v, ttl %q, %v", r.Name, b.Failure, b.TTL, err)
		}
	}
}

func TestARouteIsAskedByAFigaroOfItsOwnThatIsKilledAfterwards(t *testing.T) {
	const born = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	const fresh = `{"aria_id":"` + born + `"}`
	const spoke = `{"parts":[{"sealed":true,"nodes":[{"type":"prose"}]}]}`
	const seat = `{"rounds":[{"status":200,"rate_limit":{"unified-status":"allowed","unified-representative-claim":"seven_day","unified-overage-status":"rejected"}}]}`
	board := `{"system":{"provider":"rou2","model":"claude-opus-5-6@auto"}%s}`
	well := fmt.Sprintf(board, "")
	for _, r := range []struct {
		name, fresh, board, shown, rounds string
		well                              bool
		says                              string
		killed                            bool
	}{
		{"it answers", fresh, well, spoke, seat, true, "o: rou2/claude-opus-5-6@auto answers", true},
		{"it answers and is paid by use", fresh, well, spoke, `{"rounds":[{"status":200}]}`, false, "o: it answers, but names no subscription, so it may be paid by use", true},
		{"it refuses", fresh, fmt.Sprintf(board, `,"runtime":{"failure":{"reason":"x","category":"auth","turn":1,"at":1}}`), `{"parts":[]}`, seat, false, "o: it refused (auth)", true},
		{"figaro mints nobody", `{}`, "", "", "", false, "o: it could not be asked: figaro new: it names no figaro", false},
	} {
		log := filepath.Join(t.TempDir(), "calls")
		c := fakeCLI(t, fmt.Sprintf(`echo "$*" >> %s
case "$1" in
new) echo '%s' ;;
form) echo '%s' ;;
show) echo '%s' ;;
doctor) echo '%s' ;;
esac`, log, r.fresh, r.board, r.shown, r.rounds))
		a := c.Ask(context.Background(), "o")
		a.outfit = "o"
		calls, _ := os.ReadFile(log)
		if a.well != r.well || a.String() != r.says || strings.Contains(string(calls), "kill "+born) != r.killed || !strings.Contains(string(calls), "new -f -j -O o -S system.ttl=15m -- ") {
			t.Errorf("%s: %s, calls:\n%s", r.name, a, calls)
		}
	}
}

// The first two are the limits figaro showed on Merlin on 2026-12-30 for the
// Max seat and a KIC seat. A key and Copilot send none of them.
func TestOnlyASubscriptionWithoutPaidExtraUseIsARoute(t *testing.T) {
	round := func(status int, limits string) string {
		return fmt.Sprintf(`{"status":%d,"rate_limit":%s}`, status, limits)
	}
	max := round(200, `{"unified-7d-status":"allowed","unified-overage-disabled-reason":"out_of_credits","unified-overage-status":"rejected","unified-representative-claim":"seven_day","unified-status":"allowed"}`)
	for _, r := range []struct{ name, rounds, says string }{
		{"Max", max, ""},
		{"KIC", round(200, `{"unified-5h-status":"allowed","unified-overage-disabled-reason":"org_level_disabled","unified-overage-status":"rejected","unified-representative-claim":"five_hour","unified-status":"allowed"}`), ""},
		{"a try that was cut, then an answer", round(502, `null`) + "," + max, ""},
		{"extra use is on", round(200, `{"unified-status":"allowed","unified-overage-status":"allowed","unified-representative-claim":"seven_day"}`), "paid extra use (allowed)"},
		{"extra use pays already", round(200, `{"unified-status":"allowed","unified-overage-status":"rejected","unified-representative-claim":"overage"}`), "paid extra use"},
		{"nothing said about extra use", round(200, `{"unified-status":"allowed","unified-representative-claim":"seven_day"}`), "paid extra use (not said)"},
		{"an API key", round(200, `{"requests-remaining":"49"}`), "names no subscription"},
		{"one of two answers from a key", max + "," + round(200, `null`), "names no subscription"},
		{"no request at all", "", "shows no request"},
	} {
		got := paidByUse([]byte(`{"rounds":[` + r.rounds + `]}`))
		if (got == "") != (r.says == "") || !strings.Contains(got, r.says) {
			t.Errorf("%s: %q, want %q", r.name, got, r.says)
		}
	}
	if paidByUse([]byte("no")) == "" {
		t.Error("what cannot be read passed for a subscription")
	}
}

func TestAnAnswerIsASealedTurnThatEndsOnAWord(t *testing.T) {
	for shown, want := range map[string]bool{
		`{"parts":[{"sealed":true,"nodes":[{"type":"thinking"},{"type":"prose"}]}]}`: true,
		`{"parts":[{"sealed":false,"nodes":[{"type":"prose"}]}]}`:                    false,
		`{"parts":[{"sealed":true,"nodes":[{"type":"tool"}]}]}`:                      false,
		`{"parts":[{"sealed":true,"nodes":[]}]}`:                                     false,
		`{"parts":[]}`:                                                               false,
		`no`:                                                                         false,
	} {
		if endedOnAWord([]byte(shown)) != want {
			t.Errorf("%s: want %v", shown, want)
		}
	}
}
