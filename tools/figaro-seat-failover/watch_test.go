package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// One row of testdata/runs.json is a history: a world, then runs at given
// times, each with what the world became before it and what the run must do.
type row struct {
	Name   string   `json:"name"`
	Mode   string   `json:"mode"`
	Ask    *bool    `json:"second_try"`
	Texts  []string `json:"texts"`
	Lost   string   `json:"ledger"`
	Alarm  bool     `json:"with_alarm"`
	Routes []string `json:"routes"`
	Runs   []runRow `json:"runs"`
}

type runRow struct {
	At    string                `json:"at"`
	Mode  string                `json:"mode"`
	Seats map[string]seatChange `json:"seats"`
	World worldChange           `json:"world"`
	Want  want                  `json:"want"`
}

type seatChange struct {
	Holder   string `json:"holder"`
	Target   string `json:"target_aria"`
	OnBoard  bool   `json:"target_aria_on_its_board"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	State    string `json:"state"`
	TTL      string `json:"ttl"`
	Born     string `json:"born"`
	Good     bool   `json:"good"`
	Fails    string `json:"fails"`
	Category string `json:"category"`
	FailedAt string `json:"failed_at"`
	Retired  bool   `json:"retired"`
	Reaped   bool   `json:"reaped"`
	Gone     bool   `json:"gone"`
	Vacant   bool   `json:"vacant"`
	Unborn   bool   `json:"birth_unknown"`
}

type worldChange struct {
	AllFail     string `json:"all_fail"`
	Down        bool   `json:"down"`
	RerouteFail bool   `json:"reroute_fails"`
	RerouteLate bool   `json:"reroute_fails_and_lands_after_the_run"`

	ReadBackFail    bool                  `json:"read_back_fails"`
	RerouteCut      bool                  `json:"reroute_works_but_errors"`
	SendFail        bool                  `json:"send_fails"`
	SendCut         bool                  `json:"send_works_but_errors"`
	OnRecheck       map[string]seatChange `json:"between_read_and_move"`
	OnReroute       map[string]seatChange `json:"right_after_the_reroute"`
	Pause           *bool                 `json:"paused"`
	PauseAfter      int                   `json:"pause_after_moves"`
	PauseAfterSends int                   `json:"pause_after_sends"`
	AlarmRan        string                `json:"alarm_ran"`
	Silent          []string              `json:"silent_routes"`

	// Which reads of a role's form fail in this run, counted from 1; 0 is each of them.
	Unreadable map[string][]int `json:"unreadable_role_reads"`
	LandedFail bool             `json:"landed_cannot_be_asked"`

	// The same for a figaro's own board.
	UnreadableBoard map[string][]int `json:"unreadable_board_reads"`
}

type want struct {
	Moved    []string            `json:"moved"`
	Verdicts map[string]string   `json:"verdicts"`
	Sent     map[string][]string `json:"sent"`
	Logs     []string            `json:"logs"`
	Fault    bool                `json:"fault"`
	NoState  bool                `json:"nothing_recorded"`
	Lines    int                 `json:"lines_waiting"`
	InHour   *int                `json:"moves_in_hour"`
	Dropped  int                 `json:"dropped_lines"`
	Asked    []string            `json:"asked_routes"`
	Stranded string              `json:"stranded_since"`
}

type fixture struct {
	Texts map[string]string `json:"texts"`
	Rows  []row             `json:"rows"`
}

type world struct {
	now    time.Time
	texts  map[string]string
	roles  map[string]string
	arias  map[string]*fakeAria
	names  map[string]string
	change worldChange
	reads  map[string]int
	moved  []string
	asked  []string
	asking sync.Mutex
	sent   []sentLine
	late   []func()
	dir    string
}

type fakeAria struct {
	aria
	board board
	turn  uint64
	log   []string
	fault error
}

type sentLine struct{ to, text string }

var errDown = errors.New("figaro list: refusing to spawn an angelus")

func start() time.Time { return time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC) }

func clock(t *testing.T, s string) time.Time {
	d, err := time.ParseDuration(s)
	if err != nil {
		t.Fatalf("time %q: %v", s, err)
	}
	return start().Add(d)
}

func testConfig() config {
	c := config{King: roleID(0), Routes: []string{"default-copilot"}}
	for i, name := range seatNames {
		c.Seats = append(c.Seats, seat{Name: name, Form: roleID(i)})
	}
	c.Seats[1].Quiet, c.Seats[1].Tell = true, []string{roleID(3)}
	c.Second = []string{roleID(1), roleID(2)}
	return c
}

var seatNames = []string{"King", "Edge", "Lead", "Knight", "Inspector", "S6", "S7", "S8", "S9", "S10", "S11", "S12", "Herald", "Keel"}

func roleID(i int) string { return fmt.Sprintf("@%08x", 0xa0+i) }

func ariaID(name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return hex.EncodeToString(sum[:16])
}

// {lead} in a wanted word is the short id of the figaro named lead.
var nameInWord = regexp.MustCompile(`\{([a-z0-9]+)\}`)

func withIDs(word string) string {
	return nameInWord.ReplaceAllStringFunc(word, func(m string) string { return short(ariaID(strings.Trim(m, "{}"))) })
}

func newWorld(t *testing.T, texts map[string]string) *world {
	w := &world{now: start(), texts: texts, roles: map[string]string{}, arias: map[string]*fakeAria{}, names: map[string]string{}, dir: t.TempDir()}
	for i, name := range seatNames {
		w.roles[roleID(i)] = ariaID(name)
		w.arias[ariaID(name)] = newAria(ariaID(name))
		w.names[ariaID(name)] = strings.ToLower(name)
	}
	return w
}

func newAria(id string) *fakeAria {
	return &fakeAria{aria: aria{ID: id, State: "idle", CreatedAt: start().Add(-24 * time.Hour).UnixMilli()}, board: board{Provider: "rou2", Model: "claude-opus-5-6@auto", TTL: "0"}, turn: 5}
}

func (w *world) apply(t *testing.T, changes map[string]seatChange) {
	for name, c := range changes {
		i := slices.Index(seatNames, name)
		if i < 0 {
			t.Fatalf("no seat %q", name)
		}
		if c.Holder != "" {
			id := ariaID(c.Holder)
			if w.roles[roleID(i)] = id; w.arias[id] == nil {
				w.arias[id], w.names[id] = newAria(id), c.Holder
			}
		}
		if c.Target != "" {
			w.roles[roleID(i)] = c.Target
			continue
		}
		a := w.arias[w.roles[roleID(i)]]
		if a == nil {
			t.Fatalf("%s has no figaro to change", name)
		}
		if c.OnBoard {
			a.fault = refusal("its board carries target-aria")
		}
		if c.Provider != "" {
			a.board.Provider = c.Provider
			if c.Provider == "copilot" {
				a.board.Model = "claude-opus-5.6"
			}
		}
		if c.Model != "" {
			a.board.Model = c.Model
		}
		if c.State != "" {
			a.State = c.State
		}
		if c.TTL != "" {
			a.board.TTL = c.TTL
		}
		if c.Born != "" {
			a.CreatedAt = clock(t, c.Born).UnixMilli()
		}
		at := w.now.UnixMilli()
		if c.Retired {
			a.RetiredAt = &at
		}
		if c.Reaped {
			a.ReapedAt = &at
		}
		if c.Unborn {
			a.CreatedAt = 0
		}
		if c.Gone {
			delete(w.arias, a.ID)
		}
		if c.Vacant {
			w.roles[roleID(i)] = ""
		}
		if c.Good {
			a.turn++
			a.board.Failure = nil
		}
		if c.Fails != "" {
			w.fail(a, c.Fails, c.Category)
			if c.FailedAt != "" {
				a.board.Failure.At = clock(t, c.FailedAt).UnixMilli()
			}
		}
	}
}

func (w *world) fail(a *fakeAria, reason, category string) {
	if text, ok := w.texts[reason]; ok {
		reason = text
	}
	if category == "" {
		category = "provider_error"
	}
	a.turn++
	a.board.Failure = &failure{Reason: reason, Category: category, Turn: a.turn, At: w.now.UnixMilli()}
}

func (w *world) Arias(context.Context) (map[string]aria, error) {
	if w.change.Down {
		return nil, errDown
	}
	out := map[string]aria{}
	for id, a := range w.arias {
		out[id] = a.aria
	}
	return out, nil
}

func (w *world) Holder(_ context.Context, role string) (string, error) {
	w.reads[role]++
	if w.reads[role] == 2 {
		if c, ok := w.change.OnRecheck[seatOf(role)]; ok {
			w.apply(nil, map[string]seatChange{seatOf(role): c})
		}
	}
	if fails := w.change.Unreadable[seatOf(role)]; slices.Contains(fails, 0) || slices.Contains(fails, w.reads[role]) {
		return "", errors.New("figaro form show: timed out")
	}
	return w.roles[role], nil
}

func seatOf(role string) string {
	for i, n := range seatNames {
		if roleID(i) == role {
			return n
		}
	}
	return ""
}

func (w *world) Board(_ context.Context, id string) (board, error) {
	if w.arias[id] == nil {
		return board{}, fmt.Errorf("figaro form show: %s not found", id)
	}
	w.reads[id]++
	if slices.Contains(w.change.UnreadableBoard[w.names[id]], w.reads[id]) {
		return board{}, errors.New("figaro form show: timed out")
	}
	if w.change.ReadBackFail && slices.Contains(w.moved, id) {
		return board{}, errors.New("figaro form show: the run ends here")
	}
	return w.arias[id].board, w.arias[id].fault
}

var routes = map[string]string{
	"opus56-ant":      "anthropic/claude-opus-5-6",
	"opus56-auto":     "rou2/claude-opus-5-6@auto",
	"opus5-kic":       "rou2/anthropic-kic/claude-opus-5-5",
	"default-copilot": "copilot/claude-opus-5.6",
}

func (w *world) Ask(_ context.Context, outfit string) answer {
	w.asking.Lock()
	defer w.asking.Unlock()
	w.asked = append(w.asked, outfit)
	refused := false
	for _, a := range w.arias {
		refused = refused || a.board.route() == routes[outfit] && a.board.Failure != nil && a.board.Failure.Reason == w.texts["copilot out"]
	}
	if refused || slices.Contains(w.change.Silent, outfit) {
		return answer{route: routes[outfit], says: "it refused (rate_limited)"}
	}
	return answer{route: routes[outfit], well: true}
}

func (w *world) Reroute(_ context.Context, id, outfit string) error {
	route, ok := routes[outfit]
	if !ok {
		return fmt.Errorf("no outfit %q", outfit)
	}
	a := w.arias[id]
	if w.change.RerouteLate {
		w.late = append(w.late, func() { a.board.Provider, a.board.Model, _ = strings.Cut(route, "/") })
	}
	if w.change.RerouteFail || w.change.RerouteLate {
		return errors.New("figaro reroute: daemon restarting")
	}
	a.board.Provider, a.board.Model, _ = strings.Cut(route, "/")
	w.moved = append(w.moved, id)
	w.apply(nil, w.change.OnReroute)
	if w.change.PauseAfter > 0 && len(w.moved) == w.change.PauseAfter {
		pause(w.dir, "test", io.Discard, io.Discard)
	}
	if w.change.RerouteCut {
		return errors.New("figaro reroute: connection closed")
	}
	return nil
}

func (w *world) Send(_ context.Context, id, text string) error {
	if w.change.SendFail {
		return errors.New("figaro send: not saved yet")
	}
	w.sent = append(w.sent, sentLine{id, text})
	w.arias[id].log = append(w.arias[id].log, text)
	if len(w.sent) == w.change.PauseAfterSends {
		pause(w.dir, "test", io.Discard, io.Discard)
	}
	if w.change.SendCut {
		return errors.New("figaro send: connection closed")
	}
	return nil
}

func (w *world) Landed(_ context.Context, id, key string) (bool, error) {
	if w.change.LandedFail || w.arias[id] == nil {
		return false, errors.New("figaro queue ls: timed out")
	}
	return slices.ContainsFunc(w.arias[id].log, func(s string) bool { return strings.Contains(s, key) }), nil
}

func loadFixture(t *testing.T) fixture {
	raw, err := os.ReadFile("testdata/runs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestRuns(t *testing.T) {
	f := loadFixture(t)
	for _, r := range f.Rows {
		t.Run(r.Name, func(t *testing.T) {
			w := newWorld(t, f.Texts)
			switch r.Lost {
			case "":
				if err := writeJSON(filepath.Join(w.dir, ledgerFile), newLedger()); err != nil {
					t.Fatal(err)
				}
			case "missing":
			default:
				if err := os.WriteFile(filepath.Join(w.dir, ledgerFile), []byte(r.Lost), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for i, step := range r.Runs {
				w.step(t, r, step, fmt.Sprintf("run %d at %s", i+1, step.At))
			}
		})
	}
}

func (w *world) step(t *testing.T, r row, s runRow, where string) {
	t.Helper()
	w.now = clock(t, s.At)
	w.change, w.reads, w.moved, w.asked, w.sent = s.World, map[string]int{}, nil, nil, nil
	w.apply(t, s.Seats)
	if s.World.AllFail != "" {
		for i := range seatNames {
			w.fail(w.arias[w.roles[roleID(i)]], s.World.AllFail, "")
		}
	}
	if p := s.World.Pause; p != nil {
		if *p {
			pause(w.dir, "test", io.Discard, io.Discard)
		} else {
			resume(w.dir, io.Discard, io.Discard)
		}
	}
	before, _ := os.ReadFile(filepath.Join(w.dir, ledgerFile))
	mode := r.Mode
	if s.Mode != "" {
		mode = s.Mode
	}
	opt := options{act: mode != "shadow", ask: r.Ask == nil || *r.Ask, texts: textNames()}
	if r.Texts != nil {
		opt.texts = r.Texts
	}
	var logs bytes.Buffer
	cfg := testConfig()
	if r.Routes != nil {
		cfg.Routes = r.Routes
	}
	if r.Alarm {
		cfg.Alarm = filepath.Join(w.dir, "alarm-state")
	}
	if ran := s.World.AlarmRan; ran != "" {
		if err := writeJSON(cfg.Alarm, map[string]time.Time{"last_run": clock(t, ran)}); err != nil {
			t.Fatal(err)
		}
	}
	code := runOnce(cfg, opt, w.dir, w, func() time.Time { return w.now }, log.New(&logs, "", 0))
	if (code == exitFault) != s.Want.Fault {
		t.Errorf("%s: exit %d, want a fault: %v\n%s", where, code, s.Want.Fault, &logs)
	}
	for _, land := range w.late {
		land()
	}
	w.late = nil
	var moved []string
	for _, id := range w.moved {
		moved = append(moved, w.names[id])
	}
	if !slices.Equal(moved, s.Want.Moved) {
		t.Errorf("%s: moved %v, want %v", where, moved, s.Want.Moved)
	}
	slices.Sort(w.asked)
	if s.Want.Asked != nil && !slices.Equal(w.asked, s.Want.Asked) {
		t.Errorf("%s: asked %v, want %v", where, w.asked, s.Want.Asked)
	}
	w.checkSent(t, s.Want.Sent, where)
	for _, l := range s.Want.Logs {
		if !strings.Contains(logs.String(), withIDs(l)) {
			t.Errorf("%s: no %q in the log:\n%s", where, l, &logs)
		}
	}
	if s.Want.NoState {
		if after, _ := os.ReadFile(filepath.Join(w.dir, ledgerFile)); !bytes.Equal(before, after) {
			t.Errorf("%s: the ledger changed", where)
		}
		return
	}
	st, err := readStatus(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range s.Want.Verdicts {
		i := slices.IndexFunc(st.Seats, func(s seatStatus) bool { return s.Name == name })
		if i < 0 || !strings.HasPrefix(st.Seats[i].Verdict, v) {
			t.Errorf("%s: %s is %+v, want %q", where, name, st.Seats, v)
		}
	}
	if st.LinesWaiting != s.Want.Lines {
		t.Errorf("%s: %d lines wait, want %d", where, st.LinesWaiting, s.Want.Lines)
	}
	if st.OldestLine.IsZero() != (st.LinesWaiting == 0) || st.OldestLine.After(w.now) {
		t.Errorf("%s: %d lines wait, the oldest since %s", where, st.LinesWaiting, st.OldestLine)
	}
	if since := s.Want.Stranded; (since == "") != st.Stranded.IsZero() || since != "" && !st.Stranded.Equal(clock(t, since)) {
		t.Errorf("%s: stranded since %s, want %q", where, st.Stranded, since)
	}
	if len(st.Dropped) != s.Want.Dropped {
		t.Errorf("%s: %d dropped lines, want %d", where, len(st.Dropped), s.Want.Dropped)
	}
	if n := s.Want.InHour; n != nil && st.MovesInHour != *n {
		t.Errorf("%s: %d moves in the hour, want %d", where, st.MovesInHour, *n)
	}
}

// Every message must be expected: the want names each reader once, with words
// its messages must hold ("!word": must not) and "#2" when it gets two.
func (w *world) checkSent(t *testing.T, wants map[string][]string, where string) {
	t.Helper()
	got := map[string][]string{}
	for _, s := range w.sent {
		name := w.names[s.to]
		got[name] = append(got[name], s.text)
	}
	for name, texts := range got {
		if _, ok := wants[name]; !ok {
			t.Errorf("%s: unexpected message to %s: %v", where, name, texts)
		}
	}
	for name, words := range wants {
		all := strings.Join(got[name], "\n")
		if len(got[name]) == 0 {
			t.Errorf("%s: no message to %s", where, name)
			continue
		}
		count := 1
		for _, word := range words {
			word = withIDs(word)
			if n, ok := strings.CutPrefix(word, "#"); ok {
				count, _ = strconv.Atoi(n)
			} else if not, ok := strings.CutPrefix(word, "!"); ok && strings.Contains(all, not) {
				t.Errorf("%s: message to %s holds %q:\n%s", where, name, not, all)
			} else if !ok && !strings.Contains(all, word) {
				t.Errorf("%s: message to %s lacks %q:\n%s", where, name, word, all)
			}
		}
		if len(got[name]) != count {
			t.Errorf("%s: %d messages to %s, want %d:\n%s", where, len(got[name]), name, count, all)
		}
	}
}
