package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	lead    = "@90000002000000000000000000000000"
	knight  = "@90000003000000000000000000000000"
	handoff = "@90000004000000000000000000000000"
)

type sent struct{ role, text string }

type fakeFigaro struct {
	mu      sync.Mutex
	forms   map[string]string
	readErr map[string]error
	sendErr error
	sent    []sent
	onRead  func(form string) error
	outcome map[string]string
	tried   []string
	landed  map[string][]string
}

const notSaved = "figaro send: error: prompt: not saved yet: the disk is slow, send again"

func newFake() *fakeFigaro {
	return &fakeFigaro{forms: map[string]string{}, readErr: map[string]error{}, outcome: map[string]string{}, landed: map[string][]string{}}
}

func (f *fakeFigaro) Read(_ context.Context, form string) ([]byte, error) {
	if f.onRead != nil {
		if err := f.onRead(form); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.readErr[form]; err != nil {
		return nil, err
	}
	body, ok := f.forms[form]
	if !ok {
		return nil, fmt.Errorf("aria %s not found", form)
	}
	return []byte(body), nil
}

func (f *fakeFigaro) Send(_ context.Context, role, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tried = append(f.tried, role)
	if f.sendErr != nil {
		return f.sendErr
	}
	switch f.outcome[role] {
	case "not_saved":
		return errors.New(notSaved)
	case "lost_reply":
		f.landed[role] = append(f.landed[role], text)
		return errors.New(notSaved)
	}
	f.landed[role] = append(f.landed[role], text)
	visible, _, _ := strings.Cut(text, " [qw-")
	f.sent = append(f.sent, sent{role, visible})
	return nil
}

func (f *fakeFigaro) Landed(_ context.Context, role, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.outcome[role] == "lookup_fail" {
		return false, errors.New("figaro show: error: daemon unreachable")
	}
	return slices.ContainsFunc(f.landed[role], func(t string) bool { return strings.Contains(t, key) }), nil
}

func (f *fakeFigaro) set(form, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forms[form] = body
}

func (f *fakeFigaro) drain() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

type rig struct {
	fig  *fakeFigaro
	w    *watcher
	logs *bytes.Buffer
	out  *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	fig := newFake()
	var logs, out bytes.Buffer
	return &rig{fig: fig, logs: &logs, out: &out, w: &watcher{fig: fig, dir: t.TempDir(), log: log.New(&logs, "", 0), out: &out}}
}

func (r *rig) tick(qs ...queue) []sent {
	r.w.tick(context.Background(), qs)
	return r.fig.drain()
}

func handoffQueue(studiers ...string) queue {
	return queue{Name: "backend-handoff", Form: handoff, Owner: lead, Studiers: studiers}
}

func form(entries string) string {
	return `{"name": "backend handoff", "chartered": {"kind": "queue-form"}, "queue": {` + entries + `}}`
}

const (
	blockedDeploy = `"north-deploy": {"id": "north-deploy", "owner": "Backend Lead", "priority": 4, "state": "blocked", "state_at": "2026-12-01T20:23:48-05:00", "title": "deploy"}`
	blockedGrant  = `"north-grant": {"id": "north-grant", "owner": "Backend Lead", "state": "blocked", "state_at": "2026-12-01T20:23:48-05:00", "title": "grant"}`
	doneUnzip     = `"charter-cargo-unzip": {"id": "charter-cargo-unzip", "state": "done", "state_at": "2026-12-02T00:14:38Z"}`
	claimedNvim   = `"nvim-flake": {"id": "nvim-flake", "state": "claimed", "state_at": "2026-12-01T19:09:07-05:00", "claimed_by": {"role": "Backend Lead", "aria": "21ae", "at": "2026-12-01T22:27:27Z", "lease_until": "2026-12-02T22:27:27Z"}}`
	renewedNvim   = `"nvim-flake": {"id": "nvim-flake", "state": "claimed", "state_at": "2026-12-01T19:09:07-05:00", "claimed_by": {"role": "Backend Lead", "aria": "21ae", "at": "2026-12-02T22:00:00Z", "lease_until": "2026-12-03T22:00:00Z"}}`
	reviewBash    = `"bash-native": {"id": "bash-native", "state": "review", "state_at": "2026-12-01T19:33:07Z"}`
)

var liveShape = form(strings.Join([]string{blockedDeploy, blockedGrant, doneUnzip, claimedNvim, reviewBash}, ", "))

func TestFirstTickRecordsTheWatermarkWithoutSending(t *testing.T) {
	r := newRig(t)
	r.fig.set(handoff, liveShape)
	if got := r.tick(handoffQueue(knight)); len(got) != 0 {
		t.Fatalf("first tick sent %v", got)
	}
	l, err := loadLedger(filepath.Join(r.w.dir, strings.TrimPrefix(handoff, "@")+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{lead, knight} {
		ids := slices.Sorted(maps.Keys(l.Targets[role]))
		if fmt.Sprint(ids) != "[bash-native north-deploy north-grant nvim-flake]" {
			t.Fatalf("%s recorded %v, want the four open entries and not the done one", role, ids)
		}
	}
}

func TestNoChangeStaysSilent(t *testing.T) {
	r := newRig(t)
	r.fig.set(handoff, liveShape)
	for i := range 5 {
		if got := r.tick(handoffQueue()); len(got) != 0 {
			t.Fatalf("tick %d sent %v", i, got)
		}
	}
	if r.logs.Len() != 0 {
		t.Fatalf("idle ticks logged %q", r.logs)
	}
}

func TestOneChangeSendsExactlyOnceThenSilence(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	r.tick(q)
	r.fig.set(handoff, form(strings.Join([]string{blockedDeploy, blockedGrant, doneUnzip, claimedNvim,
		`"bash-native": {"id": "bash-native", "state": "blocked", "state_at": "2026-12-02T03:00:00Z"}`}, ", ")))
	got := r.tick(q)
	want := []sent{{lead, "Queue backend-handoff (" + handoff + ") changed: bash-native (blocked)."}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	for i := range 3 {
		if got := r.tick(q); len(got) != 0 {
			t.Fatalf("tick %d after the send sent %v", i, got)
		}
	}
}

func TestOwnerAndEachStudierAreToldOnce(t *testing.T) {
	r := newRig(t)
	q := handoffQueue(knight, lead)
	r.fig.set(handoff, form(blockedDeploy))
	r.tick(q)
	r.fig.set(handoff, form(blockedDeploy+`, "amber-falcon": {"state": "posted", "state_at": "2026-12-02T03:00:00Z"}`))
	got := r.tick(q)
	if len(got) != 2 || got[0].role != lead || got[1].role != knight {
		t.Fatalf("got %v, want the owner then the studier, once each", got)
	}
	if !strings.Contains(got[0].text, "amber-falcon (posted)") || strings.Contains(got[0].text, "north-deploy") {
		t.Fatalf("message %q names the wrong ids", got[0].text)
	}
}

func TestBlockedEntriesDoNotRetrigger(t *testing.T) {
	r := newRig(t)
	q := handoffQueue(knight)
	r.fig.set(handoff, liveShape)
	r.tick(q)
	steps := map[string]string{
		"idle":                      liveShape,
		"grace sweep drops done":    form(strings.Join([]string{blockedDeploy, blockedGrant, claimedNvim, reviewBash}, ", ")),
		"lease renewed":             form(strings.Join([]string{blockedDeploy, blockedGrant, renewedNvim, reviewBash}, ", ")),
		"entry finished":            form(strings.Join([]string{blockedDeploy, blockedGrant, renewedNvim, `"bash-native": {"id": "bash-native", "state": "done", "state_at": "2026-12-02T04:00:00Z"}`}, ", ")),
		"finished entry swept away": form(strings.Join([]string{blockedDeploy, blockedGrant, renewedNvim}, ", ")),
	}
	for _, name := range []string{"idle", "grace sweep drops done", "lease renewed", "entry finished", "finished entry swept away"} {
		r.fig.set(handoff, steps[name])
		for i := range 3 {
			if got := r.tick(q); len(got) != 0 {
				t.Fatalf("%s, tick %d: sent %v", name, i, got)
			}
		}
	}
}

func TestABackdatedPostStillSends(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	r.tick(q)
	r.fig.set(handoff, strings.Replace(liveShape, `"queue": {`, `"queue": {"old-news": {"state": "posted", "state_at": "2026-11-01T00:00:00-05:00"}, `, 1))
	got := r.tick(q)
	if len(got) != 1 || !strings.Contains(got[0].text, "old-news (posted)") {
		t.Fatalf("a post stamped before every other entry sent %v", got)
	}
}

func TestEveryFormIsReadAtOnce(t *testing.T) {
	const n = 12
	r := newRig(t)
	var started atomic.Int32
	all := make(chan struct{})
	r.fig.onRead = func(string) error {
		if started.Add(1) == n {
			close(all)
		}
		select {
		case <-all:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("the other reads never started: the tick is not fanning out")
		}
	}
	var qs []queue
	for i := range n {
		f := fmt.Sprintf("@%08x", 0xa0000000+i)
		r.fig.set(f, form(blockedDeploy))
		qs = append(qs, queue{Name: fmt.Sprint("q", i), Form: f, Owner: fmt.Sprintf("@%08x", 0xb0000000+i)})
	}
	r.tick(qs...)
	if r.logs.Len() != 0 {
		t.Fatal(r.logs)
	}
	started.Store(0)
	all = make(chan struct{})
	for i, q := range qs {
		r.fig.set(q.Form, form(blockedDeploy+fmt.Sprintf(`, "post-%d": {"state": "posted"}`, i)))
	}
	got := r.tick(qs...)
	if len(got) != n {
		t.Fatalf("%d sends for %d changed forms: %v", len(got), n, got)
	}
	for i, q := range qs {
		if !slices.Contains(got, sent{q.Owner, "Queue " + q.Name + " (" + q.Form + fmt.Sprintf(") changed: post-%d (posted).", i)}) {
			t.Fatalf("%s was not told about its own form: %v", q.Owner, got)
		}
	}
	started.Store(0)
	all = make(chan struct{})
	if got := r.tick(qs...); len(got) != 0 {
		t.Fatalf("the tick after sent %v", got)
	}
}

func TestMalformedOrEmptyQueuesAreSafe(t *testing.T) {
	good := queue{Name: "good", Form: "@11111111", Owner: "@22222222"}
	cases := map[string]struct {
		body    string
		skipped bool
	}{
		"not json":            {`{"queue": `, true},
		"not an object":       {`[1, 2]`, true},
		"queue is a list":     {`{"queue": [1]}`, true},
		"queue is a string":   {`{"queue": "x"}`, true},
		"queue is null":       {`{"queue": null}`, false},
		"no queue":            {`{"name": "q"}`, false},
		"empty queue":         {`{"queue": {}}`, false},
		"entry not an object": {`{"queue": {"bad": "x", "worse": null, "fine": {"state": "posted"}}}`, false},
		"entry without state": {`{"queue": {"bare": {}}}`, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			q := queue{Name: "odd", Form: "@33333333", Owner: "@44444444"}
			r.fig.set(q.Form, c.body)
			r.fig.set(good.Form, form(blockedDeploy))
			r.tick(q, good)
			r.fig.set(good.Form, form(blockedDeploy+`, "amber-falcon": {"state": "posted"}`))
			if got := r.tick(q, good); len(got) != 1 || got[0].role != good.Owner {
				t.Fatalf("the healthy form beside it sent %v", got)
			}
			_, err := os.Stat(filepath.Join(r.w.dir, "33333333.json"))
			if c.skipped != errors.Is(err, os.ErrNotExist) {
				t.Fatalf("skipped=%v but the watermark file stat says %v", c.skipped, err)
			}
			if c.skipped != strings.Contains(r.logs.String(), "odd @33333333: skipped") {
				t.Fatalf("logs %q", r.logs)
			}
			if c.skipped {
				return
			}
			r.fig.set(q.Form, `{"queue": {"amber-falcon": {"state": "posted"}}}`)
			if got := r.tick(q, good); len(got) != 1 || got[0].text != "Queue odd (@33333333) changed: amber-falcon (posted)." {
				t.Fatalf("a post onto a once %s queue sent %v", name, got)
			}
		})
	}
}

func TestAQueueKeyIsMatchedExactly(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, `{"queue": {}, "Queue": {}}`)
	r.tick(q)
	r.fig.set(handoff, `{"queue": {}, "Queue": {"ghost": {"state": "posted"}}}`)
	if got := r.tick(q); len(got) != 0 {
		t.Fatalf("an entry under a top key Queue sent %v", got)
	}
}

type dispatchFixture struct {
	Queue     queue `json:"queue"`
	Scenarios []struct {
		Name  string `json:"name"`
		Ticks []struct {
			Entries  map[string]any    `json:"entries"`
			Outcomes map[string]string `json:"outcomes"`
			Want     struct {
				LookedUp  []string          `json:"looked_up"`
				Sent      []string          `json:"sent"`
				Texts     map[string]string `json:"texts"`
				Pending   []string          `json:"pending"`
				Delivered bool              `json:"delivered"`
			} `json:"want"`
		} `json:"ticks"`
	} `json:"scenarios"`
}

type lookupCounter struct {
	*fakeFigaro
	looked []string
}

func (l *lookupCounter) Landed(ctx context.Context, role, key string) (bool, error) {
	l.looked = append(l.looked, role)
	return l.fakeFigaro.Landed(ctx, role, key)
}

func TestDispatchFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "dispatch.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f dispatchFixture
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			r := newRig(t)
			counter := &lookupCounter{fakeFigaro: r.fig}
			r.w.fig = counter
			entries := map[string]any{}
			for i, step := range sc.Ticks {
				if step.Entries != nil {
					entries = step.Entries
				}
				body, _ := json.Marshal(map[string]any{"queue": entries})
				r.fig.set(f.Queue.Form, string(body))
				r.fig.outcome, r.fig.tried, counter.looked = map[string]string{}, nil, nil
				maps.Copy(r.fig.outcome, step.Outcomes)
				delivered := r.w.tick(context.Background(), []queue{f.Queue})
				got := r.fig.drain()
				where := fmt.Sprintf("tick %d", i)
				if !slices.Equal(sortedOrEmpty(counter.looked), sortedOrEmpty(step.Want.LookedUp)) {
					t.Fatalf("%s: looked up %v, want %v", where, counter.looked, step.Want.LookedUp)
				}
				if !slices.Equal(sortedOrEmpty(r.fig.tried), sortedOrEmpty(step.Want.Sent)) {
					t.Fatalf("%s: sent to %v, want %v", where, r.fig.tried, step.Want.Sent)
				}
				for role, text := range step.Want.Texts {
					if !slices.Contains(got, sent{role, text}) {
						t.Fatalf("%s: %s was not told %q: %v", where, role, text, got)
					}
				}
				l, err := loadLedger(filepath.Join(r.w.dir, strings.TrimPrefix(f.Queue.Form, "@")+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if pending := slices.Collect(maps.Keys(l.Pending)); !slices.Equal(sortedOrEmpty(pending), sortedOrEmpty(step.Want.Pending)) {
					t.Fatalf("%s: pending %v, want %v", where, pending, step.Want.Pending)
				}
				if delivered != step.Want.Delivered {
					t.Fatalf("%s: delivered %v, want %v; log %q", where, delivered, step.Want.Delivered, r.logs)
				}
			}
		})
	}
}

func TestAnUnreadableFormIsSkippedAndKeepsItsWatermark(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	r.tick(q)
	r.fig.readErr[handoff] = errors.New("daemon down")
	r.fig.set(handoff, liveShape+" ")
	if got := r.tick(q); len(got) != 0 || !strings.Contains(r.logs.String(), "skipped: daemon down") {
		t.Fatalf("sent %v, logged %q", got, r.logs)
	}
	delete(r.fig.readErr, handoff)
	r.fig.set(handoff, form(blockedDeploy+`, "amber-falcon": {"state": "posted"}`))
	if got := r.tick(q); len(got) != 1 || !strings.HasSuffix(got[0].text, "changed: amber-falcon (posted).") {
		t.Fatalf("after recovery sent %v", got)
	}
}

func TestAFailedSendIsRetriedNextTick(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	r.tick(q)
	r.fig.set(handoff, form(blockedDeploy+`, "amber-falcon": {"state": "posted"}`))
	r.fig.sendErr = errors.New("role not held")
	if got := r.tick(q); len(got) != 0 || !strings.Contains(r.logs.String(), "kept for the next tick: role not held") {
		t.Fatalf("sent %v, logged %q", got, r.logs)
	}
	r.fig.sendErr = nil
	if got := r.tick(q); len(got) != 1 {
		t.Fatalf("retry sent %v", got)
	}
	if got := r.tick(q); len(got) != 0 {
		t.Fatalf("after the retry sent %v", got)
	}
}

func TestAnUnreadableWatermarkIsRecordedAfresh(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	if err := os.WriteFile(filepath.Join(r.w.dir, strings.TrimPrefix(handoff, "@")+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.tick(q); len(got) != 0 || !strings.Contains(r.logs.String(), "recorded afresh") {
		t.Fatalf("sent %v, logged %q", got, r.logs)
	}
	if got := r.tick(q); len(got) != 0 {
		t.Fatalf("second tick sent %v", got)
	}
}

func TestDryRunSendsNothingAndRecordsNothing(t *testing.T) {
	r := newRig(t)
	q := handoffQueue()
	r.fig.set(handoff, liveShape)
	r.tick(q)
	r.fig.set(handoff, form(blockedDeploy+`, "amber-falcon": {"state": "posted"}`))
	r.w.dryRun = true
	for range 2 {
		if got := r.tick(q); len(got) != 0 {
			t.Fatalf("dry run sent %v", got)
		}
	}
	if strings.Count(r.out.String(), "would tell "+lead+": ") != 2 {
		t.Fatalf("dry run printed %q", r.out)
	}
	r.w.dryRun = false
	if got := r.tick(q); len(got) != 1 {
		t.Fatalf("the real tick after two dry runs sent %v", got)
	}
}

func TestManifestKeepsWatchableQueues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roles.json")
	body := `{"figaro": "", "roles": [{"name": "x"}], "unminted": [], "queues": [
	  {"name": "backend-handoff", "form": "` + handoff + `", "owner": "` + lead + `", "studiers": ["` + knight + `"]},
	  {"name": "short-id", "form": "@4f6f", "owner": "` + lead + `", "studiers": []},
	  {"name": "again", "form": "` + handoff + `", "owner": "` + lead + `", "studiers": []},
	  {"name": "nobody", "form": "@0000000a", "owner": "", "studiers": ["knight"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m, problems, err := loadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Queues) != 1 || fmt.Sprint(m.Queues[0].targets()) != fmt.Sprint([]string{lead, knight}) {
		t.Fatalf("queues %+v", m.Queues)
	}
	want := []string{
		`queue "short-id": form "@4f6f" is not an exact form id, skipped`,
		`queue "again": form ` + handoff + ` listed twice, skipped`,
		`queue "nobody": role "" is not an exact form id, not told`,
		`queue "nobody": role "knight" is not an exact form id, not told`,
		`queue "nobody": no role to tell, skipped`,
	}
	if fmt.Sprint(problems) != fmt.Sprint(want) {
		t.Fatalf("problems\n%q\nwant\n%q", problems, want)
	}
}

type fakeCall struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

func TestMain(m *testing.M) {
	if dir := os.Getenv("FAKE_FIGARO_DIR"); dir != "" && filepath.Base(os.Args[0]) == "figaro" {
		os.Exit(fakeFigaroCLI(dir))
	}
	behindTheWall()
	os.Exit(m.Run())
}

func fakeFigaroCLI(dir string) int {
	call := fakeCall{Args: os.Args[1:], Env: map[string]string{}}
	for _, k := range callerEnv {
		if v, ok := os.LookupEnv(k); ok {
			call.Env[k] = v
		}
	}
	line, _ := json.Marshal(call)
	f, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}
	fmt.Fprintf(f, "%s\n", line)
	f.Close()
	if os.Getenv("FAKE_FIGARO_FAIL") != "" {
		fmt.Fprintln(os.Stderr, "error: provider route down")
		return 1
	}
	for _, served := range []struct {
		args []string
		file string
	}{{[]string{"form", "ls", "-j"}, "form-ls.json"}, {[]string{"list", "-j"}, "list.json"}, {[]string{"doctor", "provider", "-j", "-c", "200"}, "provider.json"}} {
		if slices.Equal(call.Args, served.args) {
			body, err := os.ReadFile(filepath.Join(dir, served.file))
			if err != nil {
				return 1
			}
			os.Stdout.Write(body)
			return 0
		}
	}
	if call.Args[0] == "send" && os.Getenv("FAKE_FIGARO_NOT_SAVED") != "" {
		fmt.Fprintln(os.Stderr, "error: prompt: not saved yet: the disk is slow, send again")
		return 1
	}
	if slices.Equal(call.Args[:2], []string{"queue", "ls"}) {
		fmt.Printf(`{"aria":%q,"epoch":"e1","queue":[]}`+"\n", call.Args[3])
		return 0
	}
	if call.Args[0] == "show" {
		fmt.Println(`{"parts":[],"more":{}}`)
		return 0
	}
	if slices.Equal(call.Args[:2], []string{"form", "show"}) && slices.Contains(call.Args, "--version") {
		fmt.Println(7)
		return 0
	}
	if slices.Equal(call.Args[:2], []string{"form", "show"}) {
		body, err := os.ReadFile(filepath.Join(dir, call.Args[3]+".json"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: attach %q: aria %s not found\n", call.Args[3], call.Args[3])
			return 1
		}
		os.Stdout.Write(body)
	}
	return 0
}

func TestTheCLIReadsAndTellsAsTheWatcher(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "figaro")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/nonexistent")
	t.Setenv("FAKE_FIGARO_DIR", dir)
	t.Setenv("FIGARO_ARIA", "0123456789abcdef0123456789abcdef")
	t.Setenv("FIGARO_CALLER", "someone else")
	t.Setenv(noSelfSpawn, "0")
	missing := "@99999999"
	manifest := filepath.Join(dir, "roles.json")
	os.WriteFile(manifest, []byte(`{"figaro": "", "queues": [
	  {"name": "backend-handoff", "form": "`+handoff+`", "owner": "`+lead+`", "studiers": []},
	  {"name": "gone", "form": "`+missing+`", "owner": "`+lead+`", "studiers": []}]}`), 0o600)
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, handoff+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(dir, "state")
	tool := func() (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--manifest", manifest, "--state", state}, reach{filepath.Join(dir, "figaro"), "http://127.0.0.1:1/nobody"}, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	if err := os.WriteFile(filepath.Join(dir, lead+".json"), []byte(`{"target-aria":"21ae0000000000000000000000000000"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write(liveShape)
	if code, out, errs := tool(); code != 0 || out != "" || !strings.Contains(errs, "gone @99999999: skipped: figaro form show: error: attach") {
		t.Fatalf("first run: %d %q %q", code, out, errs)
	}
	write(form(blockedDeploy + `, "amber-falcon": {"state": "posted"}`))
	t.Setenv("FAKE_FIGARO_NOT_SAVED", "1")
	if code, out, errs := tool(); code != 1 || out != "" || !strings.Contains(errs, "telling "+lead+" failed, kept for the next tick: figaro send: error: prompt: not saved yet") {
		t.Fatalf("second run, the send not saved: %d %q %q", code, out, errs)
	}
	os.Unsetenv("FAKE_FIGARO_NOT_SAVED")
	told := regexp.MustCompile(`^told ` + lead + `: Queue backend-handoff \(` + handoff + `\) changed: amber-falcon \(posted\)\. \[qw-[0-9a-f]{16}\]\n$`)
	if code, out, _ := tool(); code != 0 || !told.MatchString(out) {
		t.Fatalf("third run, after looking for the note and not finding it: %d %q", code, out)
	}
	if code, out, _ := tool(); code != 0 || out != "" {
		t.Fatalf("fourth run: %d %q", code, out)
	}
	f, err := os.Open(filepath.Join(dir, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var sends, reads, lookups int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c fakeCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(c.Env) != "map[FIGARO_CALLER:figaro-queue-watch FIGARO_NO_SELF_SPAWN:1]" {
			t.Fatalf("figaro ran as %v; the watcher is no aria, names itself and forbids starting a daemon", c.Env)
		}
		switch c.Args[0] {
		case "form":
			reads++
			if len(c.Args) != 5 || c.Args[2] != "--id" || c.Args[4] != "-j" {
				t.Fatalf("read %v", c.Args)
			}
		case "queue", "show":
			lookups++
			want := map[string][]string{"queue": {"queue", "ls", "--id", "21ae0000000000000000000000000000", "-j"}, "show": {"show", "21ae0000000000000000000000000000", "-n", landedTurns, "-j"}}
			if !slices.Equal(c.Args, want[c.Args[0]]) {
				t.Fatalf("lookup %v", c.Args)
			}
		case "send":
			sends++
			if fmt.Sprint(c.Args[:5]) != fmt.Sprint([]string{"send", "-f", "--id", lead, "--"}) || len(c.Args) != 6 {
				t.Fatalf("send %v", c.Args)
			}
		default:
			t.Fatalf("unexpected call %v", c.Args)
		}
	}
	if reads != 9 || sends != 2 || lookups != 2 {
		t.Fatalf("%d reads, %d sends and %d lookups over four runs, want 9, 2 and 2", reads, sends, lookups)
	}
}

func TestATickInFlightHoldsOffTheNext(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := lock(dir); !errors.Is(err, errBusy) {
		t.Fatalf("second lock: %v", err)
	}
}
