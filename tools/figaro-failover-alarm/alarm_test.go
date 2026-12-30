package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"figaro-failover-alarm/king"
)

// One row of testdata/histories.json: checks at given times, each with what
// the world became before it and every message it must send. "through" repeats
// the check each five minutes up to that time, with nothing more expected.
type history struct {
	Name   string  `json:"name"`
	Probe  bool    `json:"probe_due"`
	State  string  `json:"state"`
	Checks []check `json:"checks"`
}

type check struct {
	At      string   `json:"at"`
	Through string   `json:"through"`
	World   *world   `json:"world"`
	King    []string `json:"king"`
	Gluck   []string `json:"gluck"`
	Probed  bool     `json:"probed"`
	Tries   *int     `json:"herald_tries"`
	Asks    *int     `json:"nobody_asked"`
	Logs    []string `json:"logs"`

	// The time the Telegram must name for {asked}.
	Asked string `json:"asked"`
}

type world struct {
	Trouble string `json:"trouble"`
	Stuck   bool   `json:"stuck"`
	Down    bool   `json:"figaro_down"`
	Holder  string `json:"holder"`
	Answer  string `json:"answer"`
	SendCut bool   `json:"send_arrives_but_errors"`
	Herald  string `json:"herald"`
	Nobody  string `json:"nobody"`
	Disk    bool   `json:"state_cannot_be_written"`
	Hold    *struct {
		For string `json:"for"`
		By  string `json:"by"`
		Why string `json:"why"`
	} `json:"hold"`
	Release bool `json:"release"`
}

type fake struct {
	world
	got   map[string]string
	kings []string
	calls []string
	tried int
	asked int
	probe bool
}

var (
	errDown  = errors.New("figaro: refusing to spawn an angelus")
	errCrash = errors.New("the program dies after herald took the message")
)

func (f *fake) Failover(context.Context) trouble { return trouble{f.Trouble, f.Stuck} }

func (f *fake) Holder(context.Context, string) (string, error) {
	if f.Down {
		return "", errDown
	}
	return f.world.Holder, nil
}

func (f *fake) Listen(_ context.Context, id, key string) (king.Reading, error) {
	if f.Down {
		return king.Reading{}, errDown
	}
	return king.Reading{State: map[string]king.State{"": king.Silent, "busy": king.Busy, "answered": king.Answered}[f.world.Answer], Found: true}, nil
}

func (f *fake) Landed(_ context.Context, id, key string) (bool, error) {
	return strings.Contains(f.got[id], key), nil
}

func (f *fake) Send(_ context.Context, id, text string) error {
	if f.Down {
		return errDown
	}
	f.kings = append(f.kings, id+": "+text)
	f.got[id] += text
	if f.SendCut {
		return errors.New("figaro send: connection closed")
	}
	return nil
}

func heraldSays(what string) (string, error) {
	switch what {
	case "", "crash":
		return "sent to somebody\n", nil
	case "gone":
		return "", &king.Gone{Err: errors.New("exit status 1"), Output: "herald: Post: dial tcp: connection refused"}
	case "timeout":
		return "", &king.Gone{Err: errors.New("killed"), TimedOut: true}
	}
	return "", &king.Gone{Err: errors.New("exit status 1"), Output: "herald: no (HTTP " + what + ")"}
}

func (f *fake) Call(_ context.Context, text string) (outcome, error) {
	f.tried++
	result, err := judgeHerald(heraldSays(f.Herald))
	if result == went {
		f.calls = append(f.calls, text)
	}
	if f.Herald == "crash" {
		panic(errCrash)
	}
	return result, err
}

func (f *fake) Reaches(context.Context) (outcome, error) {
	f.asked++
	if f.Nobody == "taken" {
		return went, errors.New("herald took a message for nobody")
	}
	return judgeHerald(heraldSays(f.Nobody))
}

func (f *fake) Probe(ctx context.Context) (outcome, error) {
	f.probe = true
	return f.Reaches(ctx)
}

func start() time.Time { return time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC) }

func after(t *testing.T, s string) time.Time {
	d, err := time.ParseDuration(s)
	if err != nil {
		t.Fatal(err)
	}
	return start().Add(d)
}

func TestHistories(t *testing.T) {
	raw, err := os.ReadFile("testdata/histories.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []history
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rows); err != nil {
		t.Fatal(err)
	}
	for _, h := range rows {
		t.Run(h.Name, func(t *testing.T) { h.play(t) })
	}
}

func (h history) play(t *testing.T) {
	where := store{filepath.Join(t.TempDir(), "state"), filepath.Join(t.TempDir(), "spare")}
	first := &state{Schema: stateVersion, LastRun: start().Add(-5 * time.Minute), Probe: probe{Next: start().Add(23 * time.Hour)}}
	if h.Probe {
		first.Probe.Next = time.Time{}
	}
	if err := (store{dir: where.dir}).save(first); err != nil {
		t.Fatal(err)
	}
	switch h.State {
	case "":
	case "missing":
		os.Remove(filepath.Join(where.dir, stateFile))
	default:
		os.WriteFile(filepath.Join(where.dir, stateFile), []byte(h.State), 0o600)
	}
	defer os.Chmod(where.dir, 0o700)
	f := &fake{world: world{Holder: "king-one"}, got: map[string]string{}}
	for _, c := range h.Checks {
		at, through := after(t, c.At), after(t, c.At)
		if c.Through != "" {
			through = after(t, c.Through)
		}
		if c.World != nil {
			f.become(t, *c.World, where.dir, at)
		}
		f.kings, f.calls, f.probe, f.tried, f.asked = nil, nil, false, 0, 0
		var logs bytes.Buffer
		for now := at; !now.After(through); now = now.Add(5 * time.Minute) {
			if err := runOrCrash(where, f, now, log.New(&logs, "", 0)); err != nil {
				t.Fatalf("at %s: %v", now.Sub(start()), err)
			}
		}
		matches(t, c.At, "the King", f.kings, c.King, &logs)
		if len(c.Gluck) > 0 {
			c.Gluck[0] = strings.ReplaceAll(c.Gluck[0], "{asked}", clockTime(after(t, c.Asked), at))
		}
		matches(t, c.At, "Gluck", f.calls, c.Gluck, &logs)
		tries := len(c.Gluck)
		if c.Tries != nil {
			tries = *c.Tries
		}
		if f.tried != tries {
			t.Errorf("at %s: tried herald %d times, want %d\n%s", c.At, f.tried, tries, &logs)
		}
		if c.Asks != nil && f.asked != *c.Asks {
			t.Errorf("at %s: asked for nobody %d times, want %d", c.At, f.asked, *c.Asks)
		}
		if f.probe != c.Probed {
			t.Errorf("at %s: probed %v, want %v", c.At, f.probe, c.Probed)
		}
		for _, l := range c.Logs {
			if !strings.Contains(logs.String(), l) {
				t.Errorf("at %s: no %q in the log:\n%s", c.At, l, &logs)
			}
		}
	}
}

func runOrCrash(where store, f *fake, now time.Time, logger *log.Logger) (err error) {
	defer func() {
		if gone := recover(); gone != nil && gone != errCrash {
			panic(gone)
		}
	}()
	return runOnce(where, "@90000001", f, now, logger)
}

func (f *fake) become(t *testing.T, w world, dir string, now time.Time) {
	f.world = w
	switch w.Holder {
	case "":
		f.world.Holder = "king-one"
	case "nobody":
		f.world.Holder = ""
	}
	os.Chmod(dir, 0o700)
	if w.Release {
		os.Remove(filepath.Join(dir, holdFile))
	}
	if w.Hold != nil {
		d, err := time.ParseDuration(w.Hold.For)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(filepath.Join(dir, holdFile), hold{From: now, Until: now.Add(d), By: w.Hold.By, Why: w.Hold.Why}); err != nil {
			t.Fatal(err)
		}
	}
	if w.Disk {
		os.Chmod(dir, 0o500)
	}
}

func matches(t *testing.T, at, who string, got, want []string, logs *bytes.Buffer) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("at %s: %s got %d messages, want %d: %q\n%s", at, who, len(got), len(want), got, logs)
		return
	}
	for i, words := range want {
		for word := range strings.SplitSeq(words, " & ") {
			if not, ok := strings.CutPrefix(word, "!"); ok == strings.Contains(got[i], strings.TrimPrefix(word, "!")) {
				t.Errorf("at %s: %s got %q, want %q (not: %v)", at, who, got[i], not, ok)
			}
		}
	}
}

func TestNoCallAtTheEndOfARun(t *testing.T) {
	f := &fake{}
	st := &state{Episode: &episode{Asked: start()}}
	a := &alarm{out: f, now: start(), log: log.New(io.Discard, "", 0), st: st, save: func() error { return nil }}
	short, cancel := context.WithTimeout(context.Background(), hushTimeout/2)
	defer cancel()
	a.callGluck(short, st.Episode)
	if f.tried != 0 || !st.Call.Begun.IsZero() || !st.Episode.Called.IsZero() {
		t.Errorf("tried %d times, %+v, %+v", f.tried, st.Call, st.Episode)
	}
	a.callGluck(context.Background(), st.Episode)
	if f.tried != 1 || !st.Call.Settled {
		t.Errorf("with time enough: tried %d times, %+v", f.tried, st.Call)
	}
}

func TestTrouble(t *testing.T) {
	now := start()
	for _, r := range []struct {
		name, status, want string
		acts               bool
	}{
		{"well", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z"}`, "", true},
		{"a shadow, as set", `{"schema":1,"mode":"shadow","clean_at":"2026-12-23T01:58:00Z"}`, "", false},
		{"a shadow where it should act", `{"schema":1,"mode":"shadow","clean_at":"2026-12-23T01:58:00Z"}`, "moves nobody, though it is set to act", true},
		{"one fault, a clean run just before", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:52:00Z","fault":"x"}`, "", true},
		{"silent", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:49:00Z"}`, "has been silent since", true},
		{"clean in the future", `{"schema":1,"mode":"act","clean_at":"2026-12-23T02:05:00Z"}`, "has been silent since", true},
		{"never clean", `{"schema":1,"mode":"act"}`, "has never had a clean run", true},
		{"paused", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z","paused":true}`, "is paused", true},
		{"a line waits", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z","oldest_line_at":"2026-12-23T01:49:00Z"}`, "has held a message back since", true},
		{"a line waits for a moment", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z","oldest_line_at":"2026-12-23T01:55:00Z"}`, "", true},
		{"a dead seat that cannot be moved", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z","stranded_since":"2026-12-23T01:49:00Z"}`, "has had a dead seat it cannot move since", true},
		{"a dead seat not moved yet", `{"schema":1,"mode":"act","clean_at":"2026-12-23T01:58:00Z","stranded_since":"2026-12-23T01:55:00Z"}`, "", true},
		{"another schema", `{"schema":2,"mode":"act","clean_at":"2026-12-23T01:58:00Z"}`, "no status that can be read", true},
		{"no status", `no run has left a status`, "no status that can be read", true},
	} {
		bin := filepath.Join(t.TempDir(), "failover")
		os.WriteFile(bin, []byte("#!/bin/sh\ncat <<'X'\n"+r.status+"\nX\nexit 1\n"), 0o700)
		got := programs{failover: bin, acts: r.acts, now: func() time.Time { return now }}.Failover(context.Background())
		if (got.says == "") != (r.want == "") || !strings.Contains(got.says, r.want) || got.stuck != strings.Contains(r.want, "held a message") {
			t.Errorf("%s: %+v, want %q", r.name, got, r.want)
		}
	}
}

func TestClockTime(t *testing.T) {
	noon := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
	if got := clockTime(noon.Add(-2*time.Hour), noon); got != "10:00" {
		t.Error(got)
	}
	if got := clockTime(noon.Add(-22*time.Hour), noon); got != "14:00 on Tue Dec 22" {
		t.Error(got)
	}
}

func TestHeraldThroughHush(t *testing.T) {
	for _, r := range []struct {
		name, script string
		call         outcome
		wayIsClear   bool
	}{
		{"nobody is refused by name", `echo 'herald: herald: unknown recipient "no-such-recipient" (HTTP 400)' >&2; exit 1`, refused, true},
		{"taken", `echo "sent to somebody"`, went, false},
		{"taken, and then an error", `echo "sent to somebody"; exit 1`, went, false},
		{"another 400", `echo 'herald: herald: empty (HTTP 400)' >&2; exit 1`, refused, false},
		{"signed out", `echo 'herald: herald: no (HTTP 401)' >&2; exit 1`, refused, false},
		{"too many", `echo 'herald: herald: no (HTTP 429)' >&2; exit 1`, refused, false},
		{"the token cannot be had", `echo 'herald: mint token: HTTP 502 and no access_token' >&2; exit 1`, notReached, false},
		{"signed in, and herald is down behind the proxy", `echo 'herald: herald: HTTP 502' >&2; exit 1`, notReached, false},
		{"Spain is gone", `echo 'herald: herald: error code: 1033 (HTTP 530)' >&2; exit 1`, notReached, false},
		{"herald itself is not ready", `echo 'herald: herald: starting (HTTP 503)' >&2; exit 1`, notReached, false},
		{"hush cannot renew the sign-in", `echo 'hush: token endpoint: HTTP 502' >&2; exit 1`, notReached, false},
		{"unreachable", `echo 'herald: Post "https://x": dial tcp 1.2.3.4:443: connect: connection refused' >&2; exit 1`, notReached, false},
		{"hush has no agent", `echo 'hush: no agent' >&2; exit 1`, notReached, false},
		{"Telegram gave herald no answer", `echo 'herald: herald: telegram: timeout (HTTP 502)' >&2; exit 1`, unknown, false},
		{"the gateway waited in vain", `echo 'herald: herald: HTTP 504' >&2; exit 1`, unknown, false},
		{"the line breaks", `echo 'herald: Post "https://x": EOF' >&2; exit 1`, unknown, false},
	} {
		bin := filepath.Join(t.TempDir(), "hush")
		os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" > \"$0.args\"\n"+r.script+"\n"), 0o700)
		p := programs{hush: bin, route: "somebody"}
		if got, err := p.Call(context.Background(), "x"); got != r.call || (err == nil) != (r.call == went) {
			t.Errorf("%s: call %v %v, want %v", r.name, got, err, r.call)
		}
		if args, _ := os.ReadFile(bin + ".args"); string(args) != "herald say --to somebody --from Merlin alarm --no-button\n" {
			t.Errorf("%s: called hush with %q", r.name, args)
		}
		if _, err := p.Probe(context.Background()); (err == nil) != r.wayIsClear {
			t.Errorf("%s: probe %v", r.name, err)
		}
		if args, _ := os.ReadFile(bin + ".args"); !strings.HasPrefix(string(args), "herald say --to no-such-recipient ") {
			t.Errorf("%s: probed with %q", r.name, args)
		}
	}
	if got, _ := judgeHerald("", &king.Gone{Err: errors.New("killed"), TimedOut: true}); got != unknown {
		t.Errorf("no answer in time: %v", got)
	}
}

var nowhere = names{"/nonexistent/figaro", "/nonexistent/figaro-seat-failover", "/nonexistent/hush"}

func TestVerbs(t *testing.T) {
	dir := t.TempDir()
	now := start()
	for _, r := range []struct {
		args []string
		code int
		says string
	}{
		{nil, exitUsage, "Usage"},
		{[]string{"help"}, exitClean, "moves no seat"},
		{[]string{"run"}, exitUsage, "Usage"},
		{[]string{"run", "--king", "king", "--failover-state", dir, "--route", "x"}, exitUsage, "Usage"},
		{[]string{"run", "--king", "@90000001", "--failover-state", dir}, exitUsage, "Usage"},
		{[]string{"run", "--king", "@90000001", "--failover-state", dir, "--route", " No-Such-Recipient"}, exitUsage, "Usage"},
		{[]string{"status"}, exitFault, "no run"},
		{[]string{"begin"}, exitClean, "begun"},
		{[]string{"begin"}, exitClean, "already"},
		{[]string{"hold", "--by", "El Zapador", "--for", "121m", "take"}, exitFault, "two hours"},
		{[]string{"hold", "--for", "20m", "take"}, exitFault, "its writer"},
		{[]string{"hold", "--by", "El Zapador", "--for", "20m"}, exitFault, "its reason"},
		{[]string{"hold", "--by", "El Zapador", "--for", "2h", "take 0.105"}, exitClean, "silent until"},
		{[]string{"hold", "--by", "El Zapador", "--for", "2h", "again"}, exitFault, "take 0.105"},
		{[]string{"release"}, exitClean, "no hold"},
		{[]string{"release"}, exitClean, "no hold"},
	} {
		args := r.args
		if len(args) > 0 && args[0] != "help" {
			args = slices.Insert(slices.Clone(args), 1, "--state", dir)
		}
		var out bytes.Buffer
		if code := cli(args, nowhere, func() time.Time { return now }, &out, &out); code != r.code || !strings.Contains(out.String(), r.says) {
			t.Errorf("%v: exit %d, want %d, output %q, want %q", r.args, code, r.code, &out, r.says)
		}
	}
	for _, r := range []struct {
		st   state
		code int
		says string
	}{
		{state{LastRun: now}, exitClean, "last run"},
		{state{LastRun: now.Add(-16 * time.Minute)}, exitFault, "SILENT"},
		{state{LastRun: now, Episode: &episode{Trouble: "is paused"}}, exitFault, "is paused"},
		{state{LastRun: now, Call: call{Begun: now.Add(-time.Hour)}}, exitClean, "no Telegram before"},
		{state{LastRun: now, Probe: probe{Fault: "herald refused with HTTP 401"}}, exitFault, "NO WAY TO GLUCK"},
	} {
		r.st.Schema = stateVersion
		if err := writeJSON(filepath.Join(dir, stateFile), r.st); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if code := cli([]string{"status", "--state", dir}, nowhere, func() time.Time { return now }, &out, &out); code != r.code || !strings.Contains(out.String(), r.says) {
			t.Errorf("status: exit %d, want %d, %q", code, r.code, &out)
		}
	}
}

func TestMain(m *testing.M) {
	behindTheWall()
	os.Exit(m.Run())
}
