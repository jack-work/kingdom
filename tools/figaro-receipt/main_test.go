package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fixture struct {
	Now     time.Time                 `json:"now"`
	FormID  string                    `json:"form_id"`
	Version uint64                    `json:"version"`
	Aria    string                    `json:"aria"`
	Roles   map[string]string         `json:"roles"`
	Common  map[string]any            `json:"common"`
	Forms   map[string]map[string]any `json:"forms"`
	Tops    map[string]map[string]any `json:"tops"`
	Cases   []fixtureCase             `json:"cases"`
	Targets map[string]any            `json:"targets"`
	roles   string
	archive string
}

type fixtureCase struct {
	Name    string              `json:"name"`
	Form    string              `json:"form"`
	Writer  string              `json:"writer"`
	Args    []string            `json:"args"`
	Faults  storeFaults         `json:"faults"`
	Archive string              `json:"archive"`
	Held    bool                `json:"held"`
	Owners  map[string][]string `json:"owners"`
	Want    struct {
		Archived bool           `json:"archived"`
		Code     int            `json:"code"`
		Out      string         `json:"out"`
		Err      string         `json:"err"`
		Sets     int            `json:"sets"`
		Added    map[string]any `json:"added"`
		Archive  map[string]any `json:"archive"`
	} `json:"want"`
}

const entry = "clock-watch"

func loadFixture(t *testing.T) fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	seats := map[string]map[string]string{}
	var cross []string
	for class, form := range f.Roles {
		switch class {
		case "stranger":
		case "king", "edge", "inspector":
			seats[form] = map[string]string{"seat": class}
			cross = append(cross, form)
		default:
			seats[form] = map[string]string{"seat": class, "regiment": "backend"}
		}
	}
	raw, _ = json.Marshal(map[string]any{"v": 1, "roles": seats, "cross_regiment": cross, "targets": f.Targets})
	f.roles = filepath.Join(t.TempDir(), "role-seats.json")
	if err := os.WriteFile(f.roles, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) policy() policy {
	return policy{writes: true, movesTo: stageOwners, next: handOffs}
}

func (f fixture) form(t *testing.T, name string) map[string]any {
	t.Helper()
	queue, ok := f.Forms[name]
	if !ok {
		t.Fatalf("no form %q in the fixture", name)
	}
	var form map[string]any
	raw, _ := json.Marshal(f.Common)
	json.Unmarshal(raw, &form)
	raw, _ = json.Marshal(queue)
	var entries map[string]any
	json.Unmarshal(raw, &entries)
	maps.Copy(form["queue"].(map[string]any), entries)
	maps.Copy(form, f.Tops[name])
	return form
}

func (f fixture) env(writer string) func(string) string {
	return func(k string) string {
		switch k {
		case envRole:
			return f.Roles[writer]
		case envAria:
			return f.Aria
		}
		return ""
	}
}

func (f fixture) runAgainst(store figaro, writer string, args []string, pol policy) (int, string, string) {
	var stdout, stderr bytes.Buffer
	full := append([]string{"--form", f.FormID, "--seats", f.roles, "--archive", f.archive}, args...)
	code := run(full, &stdout, &stderr, f.env(writer), pol, func() time.Time { return f.Now }, func(string) figaro { return store })
	return code, stdout.String(), stderr.String()
}

func TestEveryFixtureCase(t *testing.T) {
	f := loadFixture(t)
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			f := f
			f.archive = t.TempDir()
			if c.Archive != "no_repo" {
				if out, err := exec.Command("git", "init", "-q", f.archive).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v %s", err, out)
				}
			}
			name := archiveName(request{form: f.FormID, entry: entry, event: argAfter(c.Args, "--event")}, f.Now.UTC())
			switch c.Archive {
			case "other":
				os.MkdirAll(filepath.Dir(filepath.Join(f.archive, name)), 0o755)
				os.WriteFile(filepath.Join(f.archive, name), []byte("{}\n"), 0o644)
			case "retried":
				stuck := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, c.Form), Faults: storeFaults{Stale: 1000}}
				if code, _, _ := f.runAgainst(stuck, c.Writer, c.Args, f.policy()); code == 0 {
					t.Fatal("the first close was meant to fail after archiving")
				}
			}
			before := f.form(t, c.Form)
			store := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, c.Form), Faults: c.Faults, Owners: c.Owners}
			if in := c.Faults.Interleave; in != nil {
				store.Faults.Interleave = nil
				store.beforeFirstSet = func() {
					if code, out, errs := f.runAgainst(store, in.Writer, in.Args, f.policy()); code != 0 {
						t.Fatalf("interleaved writer: %d %q %q", code, out, errs)
					}
				}
			}
			pol := f.policy()
			pol.writes = !c.Held
			kept := snapshotArchive(t, f.archive)
			code, out, errs := f.runAgainst(store, c.Writer, c.Args, pol)
			if strings.Contains(out+errs, "SECRET") {
				t.Fatalf("an entry body reached the output: %q %q", out, errs)
			}
			if code != c.Want.Code || strings.TrimSpace(out) != c.Want.Out || !strings.Contains(errs, c.Want.Err) || (c.Want.Err == "") != (errs == "") {
				t.Fatalf("got %d %q %q, want %d %q %q", code, out, errs, c.Want.Code, c.Want.Out, c.Want.Err)
			}
			committed, _ := exec.Command("git", "-C", f.archive, "log", "--format=%s", "--", name).Output()
			if got := strings.Count(string(committed), "queue archive:"); got != map[bool]int{true: 1}[c.Want.Archived] && c.Archive != "other" {
				t.Fatalf("%d archive commits of %s, want archived %v", got, name, c.Want.Archived)
			}
			if c.Want.Archived {
				shown, err := exec.Command("git", "-C", f.archive, "show", "HEAD:"+filepath.ToSlash(name)).Output()
				var got map[string]any
				if err != nil || json.Unmarshal(shown, &got) != nil || c.Want.Archive == nil || !sameJSON(got, c.Want.Archive) {
					t.Fatalf("archived %s at HEAD:\n%s\nwant %v (%v)", name, shown, c.Want.Archive, err)
				}
			}
			if !c.Want.Archived && !snapshotArchive(t, f.archive).same(kept) {
				t.Fatal("nothing was to be archived, yet the archive changed")
			}
			if len(store.Sets) != c.Want.Sets {
				t.Fatalf("%d set calls, want %d", len(store.Sets), c.Want.Sets)
			}
			for _, key := range store.Sets {
				if key != "queue."+entry {
					t.Fatalf("wrote %s", key)
				}
			}
			want := before
			if c.Want.Added != nil {
				want = f.form(t, c.Form)
				target := want["queue"].(map[string]any)[entry].(map[string]any)
				for k, v := range c.Want.Added {
					if v == nil {
						delete(target, k)
					} else {
						target[k] = v
					}
				}
			}
			if !sameJSON(store.Form, want) {
				got, _ := json.Marshal(walk(store.Form, []string{"queue", entry}))
				t.Fatalf("form after:\n%s", got)
			}
		})
	}
}

func TestLiveProducerWritesAreHeldUntilReview(t *testing.T) {
	if livePolicy.writes {
		t.Fatal("live producer writes are on; they stay held until the King's live review")
	}
	f := loadFixture(t)
	store := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, "legacy")}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--form", f.FormID, "--seats", f.roles, "--archive", throwawayArchive(t), "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z"},
		&stdout, &stderr, f.env("lead"), livePolicy, func() time.Time { return f.Now }, func(string) figaro { return store })
	if code != exitFault || len(store.Sets) != 0 || !strings.Contains(stderr.String(), "held: would record r1 move claimed") {
		t.Fatalf("live policy: %d, %d sets, %q", code, len(store.Sets), stderr.String())
	}
}

func TestARoleSeatsFileThatCannotBeReadStopsBeforeAnyRead(t *testing.T) {
	f := loadFixture(t)
	for name, body := range map[string]string{"missing": "", "not json": "{", "another version": `{"v": 2, "roles": {}}`, "roles.json in its place": `{"roles": []}`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "role-seats.json")
			if body != "" {
				os.WriteFile(path, []byte(body), 0o600)
			}
			var stdout, stderr bytes.Buffer
			connects := 0
			code := run([]string{"--form", f.FormID, "--seats", path, "--archive", throwawayArchive(t), "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z"},
				&stdout, &stderr, f.env("lead"), f.policy(), func() time.Time { return f.Now }, func(string) figaro { connects++; return nil })
			if code != exitFault || connects != 0 || !strings.Contains(stderr.String(), "role seats") {
				t.Fatalf("%d, %d connects, %q", code, connects, stderr.String())
			}
		})
	}
}

func TestUsageIsRefusedBeforeAnyRead(t *testing.T) {
	f := loadFixture(t)
	good := []string{"--form", f.FormID, "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z"}
	with := func(k, v string) []string {
		out := slices.Clone(good)
		out[slices.Index(out, k)+1] = v
		return out
	}
	cases := []struct {
		name string
		args []string
		env  func(string) string
	}{
		{"short form id", with("--form", "@0b20"), f.env("lead")},
		{"entry with a dot", with("--entry", "a.b"), f.env("lead")},
		{"unknown stage", with("--stage", "done"), f.env("lead")},
		{"event with a space", with("--event", "a b"), f.env("lead")},
		{"due not RFC3339", with("--due", "tomorrow"), f.env("lead")},
		{"state with a space", append(slices.Clone(good), "--state", "un blocked"), f.env("lead")},
		{"evidence with a space", append(slices.Clone(good), "--evidence", "a b"), f.env("lead")},
		{"evidence repeated", append(slices.Clone(good), "--evidence", "a", "--evidence", "a"), f.env("lead")},
		{"positional argument", append(slices.Clone(good), "extra"), f.env("lead")},
		{"no role in the environment", good, func(k string) string { return map[string]string{envAria: f.Aria}[k] }},
		{"no aria in the environment", good, func(k string) string { return map[string]string{envRole: f.Roles["lead"]}[k] }},
		{"a role that is not a form id", good, func(k string) string { return map[string]string{envRole: "lead", envAria: f.Aria}[k] }},
		{"unknown flag --by", append(slices.Clone(good), "--by", f.Roles["lead"]), f.env("lead")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, "legacy")}
			var stdout, stderr bytes.Buffer
			reads := 0
			code := run(append([]string{"--archive", throwawayArchive(t)}, c.args...), &stdout, &stderr, c.env, f.policy(), func() time.Time { return f.Now }, func(string) figaro { reads++; return store })
			if code != exitUsage || reads != 0 || stdout.Len() != 0 {
				t.Fatalf("%d, %d connects, %q", code, reads, stdout.String())
			}
		})
	}
}

type stubCall struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestMain(m *testing.M) {
	if dir := os.Getenv("STUB_FIGARO_DIR"); dir != "" && filepath.Base(os.Args[0]) == "figaro" {
		os.Exit(stubFigaro(dir, os.Args[1:]))
	}
	behindTheWall()
	var canary *captainsLogCanary
	if realHome, err := os.UserHomeDir(); err == nil {
		canary = watchCaptainsLog(realHome)
	}
	root, err := isolate()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate the tests: %v\n", err)
		os.RemoveAll(root)
		os.Exit(3)
	}
	code := m.Run()
	os.RemoveAll(root)
	if canary != nil {
		if harm := canary.check(); len(harm) > 0 {
			fmt.Fprintf(os.Stderr, "the tests wrote to the real captains-log %s:\n  %s\n", canary.dir, strings.Join(harm, "\n  "))
			code = 1
		}
	}
	os.Exit(code)
}

func stubFigaro(dir string, args []string) int {
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 3
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 3
	}
	call := stubCall{Args: args, Env: map[string]string{}}
	for _, k := range []string{envAria, envRole, "FIGARO_CALLER", noSelfSpawn} {
		if v, ok := os.LookupEnv(k); ok {
			call.Env[k] = v
		}
	}
	line, _ := json.Marshal(call)
	log, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}
	fmt.Fprintf(log, "%s\n", line)
	log.Close()
	statePath := filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return 3
	}
	var store memForm
	if err := json.Unmarshal(raw, &store); err != nil {
		return 3
	}
	ctx := context.Background()
	code := 0
	switch {
	case len(args) == 5 && args[0] == "form" && args[1] == "show" && args[2] == "--id" && args[4] == "--version":
		v, err := store.Version(ctx, args[3])
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Println(v)
	case len(args) == 5 && args[0] == "form" && args[1] == "show" && args[2] == "--id" && args[4] == "-j":
		body, err := store.Show(ctx, args[3])
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		os.Stdout.Write(body)
	case len(args) == 8 && args[0] == "form" && args[1] == "log" && args[3] == "-k" && args[5] == "-n" && args[7] == "-j":
		body, err := store.Log(ctx, args[2], args[4])
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		os.Stdout.Write(body)
	case len(args) == 7 && args[0] == "set" && args[1] == "--id" && args[3] == "--if-version":
		var want uint64
		fmt.Sscan(args[4], &want)
		answer, err := store.Set(ctx, args[2], want, args[5], []byte(args[6]))
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: set: %v\n", strings.TrimPrefix(err.Error(), "figaro set: "))
			code = 1
			break
		}
		verb := "set"
		if answer.unchanged {
			verb = "unchanged:"
		}
		fmt.Fprintf(os.Stderr, "%s %s = %s (figaro stub) @%d\n", verb, args[5], args[6], answer.version)
	default:
		fmt.Fprintf(os.Stderr, "error: the stub refuses %v\n", args)
		return 9
	}
	raw, _ = json.Marshal(&store)
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		return 3
	}
	return code
}

type stub struct {
	dir, bin string
}

func newStub(t *testing.T, f fixture, form string) stub {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "figaro")
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_FIGARO_DIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	raw, _ := json.Marshal(&memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, form)})
	if err := os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return stub{dir: dir, bin: bin}
}

func (s stub) run(f fixture, writer string, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	full := append([]string{"--form", f.FormID, "--seats", f.roles, "--figaro", s.bin, "--archive", s.dir}, args...)
	code := run(full, &stdout, &stderr, f.env(writer), f.policy(), func() time.Time { return f.Now }, dial)
	return code, stdout.String(), stderr.String()
}

func (s stub) calls(t *testing.T) []stubCall {
	t.Helper()
	fh, err := os.Open(filepath.Join(s.dir, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var out []stubCall
	sc := bufio.NewScanner(fh)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var c stubCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func (s stub) state(t *testing.T) *memForm {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m memForm
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestTheCLIReadsTwiceAroundOneSetAndPassesTheCallerThrough(t *testing.T) {
	f := loadFixture(t)
	s := newStub(t, f, "legacy")
	t.Setenv(envAria, f.Aria)
	t.Setenv("FIGARO_CALLER", "")
	os.Unsetenv("FIGARO_CALLER")
	t.Setenv(noSelfSpawn, "")
	os.Unsetenv(noSelfSpawn)
	code, out, errs := s.run(f, "lead", "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z")
	if code != 0 || out != "recorded r1 move claimed at version 8\n" || errs != "" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	version := []string{"form", "show", "--id", f.FormID, "--version"}
	show := []string{"form", "show", "--id", f.FormID, "-j"}
	calls := s.calls(t)
	var argv [][]string
	for _, c := range calls {
		if fmt.Sprint(c.Env) != fmt.Sprint(map[string]string{envAria: f.Aria, noSelfSpawn: "1"}) {
			t.Fatalf("figaro ran with %v; the writer's aria must reach figaro untouched, and figaro must never start a daemon", c.Env)
		}
		argv = append(argv, c.Args)
	}
	ownerLog := []string{"form", "log", f.FormID, "-k", "queue." + entry + ".owner", "-n", "1000", "-j"}
	if len(argv) != 8 || !slices.Equal(argv[0], version) || !slices.Equal(argv[1], show) || !slices.Equal(argv[2], version) ||
		!slices.Equal(argv[3], ownerLog) ||
		!slices.Equal(argv[4][:6], []string{"set", "--id", f.FormID, "--if-version", "7", "queue." + entry}) ||
		!slices.Equal(argv[5], version) || !slices.Equal(argv[6], show) || !slices.Equal(argv[7], version) {
		t.Fatalf("argv %q", argv)
	}
	var written map[string]any
	if err := json.Unmarshal([]byte(argv[4][6]), &written); err != nil || written["title"] != "SECRET title" || written["claimed_by"] != "aaaaaaa2" {
		t.Fatalf("the set did not carry the whole entry: %v", err)
	}
	if st := s.state(t); st.Ver != 8 || walk(st.Form, []string{"queue", entry, "receipt", "event"}) != "e1" {
		t.Fatalf("stub at %d", st.Ver)
	}
	code, out, _ = s.run(f, "lead", "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z")
	if code != 0 || out != "already recorded r1\n" || len(s.calls(t)) != 11 {
		t.Fatalf("repeat: %d %q, %d calls", code, out, len(s.calls(t)))
	}
}

func TestAStaleRefusalFromTheCLIIsReReadNotRepeatedBlind(t *testing.T) {
	f := loadFixture(t)
	s := newStub(t, f, "legacy")
	st := s.state(t)
	st.Faults.Stale = 1
	raw, _ := json.Marshal(st)
	os.WriteFile(filepath.Join(s.dir, "state.json"), raw, 0o600)
	code, out, errs := s.run(f, "lead", "--entry", entry, "--stage", "claimed", "--event", "e1", "--due", "2026-12-20T21:00:00Z")
	if code != 0 || out != "recorded r1 move claimed at version 9\n" || errs != "" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	var sets []string
	for _, c := range s.calls(t) {
		if c.Args[0] == "set" {
			sets = append(sets, c.Args[4])
		}
	}
	if !slices.Equal(sets, []string{"7", "8"}) {
		t.Fatalf("set at versions %v, want 7 then the re-read 8", sets)
	}
}

func TestManyProducersAtOnceLeaveOneRecordPerEventAndAnUnbrokenHistory(t *testing.T) {
	f := loadFixture(t)
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same event %v", same), func(t *testing.T) {
			s := newStub(t, f, "claimed")
			const n = 6
			codes := make([]int, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					event, due := "renew-same", "2026-12-21T00:00:00Z"
					if !same {
						event, due = fmt.Sprintf("renew-%d", i), f.Now.Add(time.Duration(3+i)*time.Hour).Format(time.RFC3339)
					}
					codes[i], _, _ = s.run(f, "lead", "--entry", entry, "--stage", "claimed", "--event", event, "--due", due)
				})
			}
			wg.Wait()
			raw, _ := json.Marshal(walk(s.state(t).Form, []string{"queue", entry}))
			var got map[string]json.RawMessage
			json.Unmarshal(raw, &got)
			recs, err := history(got)
			if err != nil {
				t.Fatalf("history after the race: %v", err)
			}
			seen := map[string]int{}
			for _, r := range recs {
				seen[r.Event]++
			}
			for i, code := range codes {
				event := "renew-same"
				if !same {
					event = fmt.Sprintf("renew-%d", i)
				}
				if code == 0 && seen[event] != 1 {
					t.Fatalf("producer %d exited 0 but %s is recorded %d times", i, event, seen[event])
				}
				if code != 0 && seen[event] != 0 {
					t.Fatalf("producer %d failed but %s is recorded", i, event)
				}
			}
			if same && (len(recs) != 2 || slices.Contains(codes, 1)) {
				t.Fatalf("one event from %d producers: %d records, codes %v", n, len(recs), codes)
			}
		})
	}
}

func TestFigaroErrorsAreRelayedWithoutBodies(t *testing.T) {
	cases := []struct{ stderr, want string }{
		{"error: attach \"@0b209cbd\": aria not found\nmore", "error: attach \"@0b209cbd\": aria not found"},
		{"set queue.x = {\"title\":\"SECRET\"} (figaro x) @3", "(output withheld)"},
		{strings.Repeat("x", 201), "(output withheld)"},
		{"", ""},
	}
	for _, c := range cases {
		if got := safeLine(c.stderr); got != c.want {
			t.Fatalf("safeLine(%q) = %q, want %q", c.stderr, got, c.want)
		}
	}
}

func TestRoleClassesComeFromTheRoleSeatsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "role-seats.json")
	os.WriteFile(path, []byte(`{"v": 1, "roles": {
		"@11111111111111111111111111111111": {"seat": "lead"},
		"@90000001": {"seat": "king"},
		"@22222222222222222222222222222222": {"seat": "executor"},
		"@33333333333333333333333333333333": {"seat": "clerk", "title": "a later field"},
		"@44444444444444444444444444444444": {},
		"@9644706": {"seat": "king"}
	}}`), 0o600)
	want := roleClasses{
		"@11111111111111111111111111111111": "lead",
		"@90000001":                         "king",
		"@22222222222222222222222222222222": "executor",
		"@33333333333333333333333333333333": "other",
		"@44444444444444444444444444444444": "other",
	}
	if got, err := loadRoleSeats(path); err != nil || !maps.Equal(got.class, want) {
		t.Fatalf("classes %v %v, want %v", got, err, want)
	}
}
