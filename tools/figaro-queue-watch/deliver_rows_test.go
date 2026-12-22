package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type deliverWant struct {
	Requests   *int     `json:"requests"`
	Sent       *[]int64 `json:"sent"`
	Error      bool     `json:"error"`
	Waiting    bool     `json:"waiting"`
	Acked      *int64   `json:"acked"`
	Kept       *[]int64 `json:"kept"`
	Applied    *int64   `json:"applied"`
	Stored     *[]int64 `json:"stored"`
	Failures   *int     `json:"failures"`
	AckMissing *bool    `json:"ack_missing"`
	Conflict   *bool    `json:"conflict"`
	BatchMax   *int     `json:"batch_max"`
	NewEpoch   bool     `json:"new_epoch"`
	ReplayAck  string   `json:"replay_ack"`
	LogHas     string   `json:"log_has"`
	Tokens     *int     `json:"token_runs"`
	LogLacks   string   `json:"log_lacks"`
}

type deliverStep struct {
	Append     int                        `json:"append"`
	Wipe       bool                       `json:"wipe"`
	SkipAgent  bool                       `json:"skip_agent"`
	TokenFail  bool                       `json:"token_fail"`
	Down       bool                       `json:"down"`
	LoseReply  bool                       `json:"lose_reply"`
	FailCommit bool                       `json:"fail_commit"`
	Drop       []int64                    `json:"drop"`
	AckEpoch   string                     `json:"ack_epoch"`
	AckAbove   bool                       `json:"ack_above"`
	AckHeaders *int                       `json:"ack_headers"`
	Status     int                        `json:"status"`
	RetryAfter string                     `json:"retry_after"`
	Fill       string                     `json:"fill"`
	Consume    string                     `json:"consume"`
	Restart    bool                       `json:"restart"`
	Replay     *int                       `json:"replay"`
	ConflictAt int64                      `json:"conflict_at"`
	After      int                        `json:"after"`
	Unknown    bool                       `json:"unknown_client"`
	ClockOff   bool                       `json:"clock_off"`
	Busy       bool                       `json:"clock_busy"`
	LogHeld    bool                       `json:"log_held"`
	Page       string                     `json:"page"`
	TokenLeaks bool                       `json:"token_command_leaks"`
	Skew       int                        `json:"skew"`
	Slow       int                        `json:"slow_s"`
	Record     map[string]json.RawMessage `json:"record"`
	LoseRecord bool                       `json:"lose_record"`
	AgentOnly  bool                       `json:"agent_only"`
	NoPrune    bool                       `json:"no_prune_after"`
	RestoreTo  *int64                     `json:"restore_to"`
	Want       deliverWant                `json:"want"`
}

type deliverScenario struct {
	Name       string        `json:"name"`
	Logical    int64         `json:"logical"`
	RequestMax int64         `json:"request_max"`
	Batch      int           `json:"batch"`
	MaxRows    int64         `json:"max_rows"`
	WireMax    int           `json:"wire_max"`
	WireHour   int64         `json:"wire_per_hour"`
	Steps      []deliverStep `json:"steps"`
}

const (
	fixtureToken   = "fixture-token-not-a-secret"
	tokenPart      = "fixture-toke"
	tokenNoise     = "hush: agent locked"
	tokenNoiseRep  = 400
	liveClockBytes = 32 << 20
)

type sharedLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *sharedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *sharedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func TestTheDeliveryAgentAgainstAFigscopeReceiver(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "deliver.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		About     string            `json:"about"`
		Scenarios []deliverScenario `json:"scenarios"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	var stdLog sharedLog
	defer log.SetOutput(log.Writer())
	log.SetOutput(&stdLog)
	base := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	for _, sc := range f.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
			clockDir, agentDir := t.TempDir(), filepath.Join(t.TempDir(), "deliver")
			box := outbox{dir: filepath.Join(clockDir, "outbox")}
			model := newReceiverModel(cmp.Or(sc.Logical, liveClockBytes/4), cmp.Or(sc.RequestMax, liveClockBytes/16))
			model.maxRows = cmp.Or(sc.MaxRows, receiverMaxRows)
			rc := newReceiver(model, fixtureToken, cmp.Or(sc.WireMax, receiverWireMax), cmp.Or(sc.WireHour, receiverWireHour))
			srv := httptest.NewServer(rc)
			defer func() { srv.Close() }()
			ran := filepath.Join(t.TempDir(), "token-runs")
			tokenRuns := func() int {
				raw, _ := os.ReadFile(ran)
				return strings.Count(string(raw), "\n")
			}
			good := tokenCommand("echo >> '" + ran + "'; printf '%s\\n' " + fixtureToken)
			bad := tokenCommand("echo >> '" + ran + "'; " + fmt.Sprintf("i=0; while [ $i -lt %d ]; do printf '%%s ' '%s' >&2; i=$((i+1)); done; exit 1", tokenNoiseRep, tokenNoise))
			leaks := tokenCommand("echo >> '" + ran + "'; echo " + fixtureToken + "; echo 'debug: got " + fixtureToken + "' >&2; exit 1")
			var prev status
			found := false
			lastEpoch := ""
			made := 0
			real := base
			for i, s := range sc.Steps {
				where := fmt.Sprintf("step %d", i)
				if i > 0 {
					real = real.Add(time.Duration(cmp.Or(s.After, 5)) * time.Minute)
				}
				now := real.Add(time.Duration(s.Skew) * time.Minute)
				var logs strings.Builder
				c := &clock{dir: clockDir, delivery: agentDir, log: log.New(&logs, "", 0)}
				if s.Wipe {
					os.RemoveAll(box.dir)
				}
				epoch, err := box.ensureEpoch()
				if err != nil {
					t.Fatal(err)
				}
				if lastEpoch != "" && (epoch != lastEpoch) != s.Want.NewEpoch {
					t.Fatalf("%s: epoch %s after %s, new epoch wanted %v", where, epoch, lastEpoch, s.Want.NewEpoch)
				}
				lastEpoch = epoch
				if s.LoseRecord {
					os.Remove(deliveryPath(agentDir))
				}
				if s.Record != nil {
					raw, err := os.ReadFile(deliveryPath(agentDir))
					if err != nil {
						t.Fatal(err)
					}
					held := map[string]json.RawMessage{}
					if err := json.Unmarshal(raw, &held); err != nil {
						t.Fatal(err)
					}
					maps.Copy(held, s.Record)
					if err := writeJSONAtomic(deliveryPath(agentDir), held); err != nil {
						t.Fatal(err)
					}
				}
				if !s.AgentOnly {
					dl, err := c.takeAck(box, epoch)
					if err != nil {
						t.Fatalf("%s: the clock could not take the ack: %s", where, logs.String())
					}
					var moves []transition
					for range s.Append {
						made++
						moves = append(moves, transition{Key: fmt.Sprintf("work/e%04d/late", made), Queue: "work", Entry: fmt.Sprintf("e%04d", made), Condition: "late", Transition: resolved})
					}
					if _, err := box.append(moves, prev.Seq+1, now); err != nil {
						t.Fatal(err)
					}
					seen := newSummary(now)
					ackTick, err := c.judgeDelivery(&seen, box, prev, found, dl)
					if err != nil {
						t.Fatal(err)
					}
					missing := slices.ContainsFunc(seen.findings, func(f finding) bool { return f.Condition == "ack_missing" })
					if w := s.Want.AckMissing; w != nil && missing != *w {
						t.Fatalf("%s: ack_missing %v, want %v (tallies %v)", where, missing, *w, seen.tallies)
					}
					head, _ := box.head()
					prev = status{Schema: statusSchema, Host: "merlin", CompletedAt: now, Seq: prev.Seq + 1, Epoch: epoch, EventsThrough: head.Seq, AckTick: ackTick, Sources: map[string]string{"work": "ok"}, Conditions: []condition{}}
					found = true
					if err := box.recordTick(prev.Seq); err != nil {
						t.Fatal(err)
					}
					if err := writeJSONAtomic(filepath.Join(clockDir, "status.json"), prev); err != nil {
						t.Fatal(err)
					}
				}
				if s.Restart {
					srv.Close()
					srv = httptest.NewServer(rc)
				}
				if s.Fill != "" {
					for q := int64(1); ; q++ {
						a := model.apply(rcvRequest{stream: s.Fill, epoch: "F", events: []rcvRecord{{kind: "event", seq: q, id: fmt.Sprint(q), body: "filler"}}}, false)
						if a.status != 200 || !slices.Contains(model.stored(s.Fill, "F"), q) {
							break
						}
					}
				}
				if s.RestoreTo != nil {
					model.restore(clockStream, epoch, *s.RestoreTo)
				}
				if s.Consume != "" {
					model.prune(s.Consume, "F", 1<<40)
				}
				if s.ConflictAt > 0 {
					model.mu.Lock()
					k := rcvKey{clockStream, epoch}
					if model.st.events[k] == nil {
						model.st.events[k] = map[int64]rcvEvent{}
					}
					model.st.events[k][s.ConflictAt] = rcvEvent{id: "someone-else", size: 1}
					model.mu.Unlock()
				}
				rc.mu.Lock()
				rc.now = real
				rc.faults = receiverFaults{unknownClient: s.Unknown, clockOff: s.ClockOff, busy: s.Busy, logHeld: s.LogHeld, page: s.Page, down: s.Down, loseReply: s.LoseReply, failCommit: s.FailCommit, drop: s.Drop, ackEpoch: s.AckEpoch, ackAbove: s.AckAbove, ackHeaders: s.AckHeaders, status: s.Status, retryAfter: s.RetryAfter}
				before := len(rc.seen)
				var replay []byte
				if s.Replay != nil {
					replay = rc.seen[*s.Replay].raw
				}
				rc.mu.Unlock()
				if s.Replay != nil {
					a := model.apply(mustParse(t, replay), false)
					if strings.Replace(a.ack, epoch, "E", 1) != s.Want.ReplayAck {
						t.Fatalf("%s: replay of request %d answered %q, want %q", where, *s.Replay, a.ack, s.Want.ReplayAck)
					}
					before = len(rc.seen)
				}
				if !s.SkipAgent {
					token := good
					if s.TokenFail {
						token = bad
					}
					if s.TokenLeaks {
						token = leaks
					}
					snk := newHTTPSink(srv.URL+"/v1/logs", "merlin", token)
					runsBefore := tokenRuns()
					post := courier{box: box, status: filepath.Join(clockDir, "status.json"), state: agentDir, sink: snk, batch: sc.Batch, now: func() time.Time {
						if tokenRuns() > runsBefore {
							return now.Add(time.Duration(s.Slow) * time.Second)
						}
						return now
					}}
					var agentLog strings.Builder
					clockBefore := treeOf(t, clockDir)
					code := deliver(context.Background(), post, log.New(&agentLog, "", 0))
					if after := treeOf(t, clockDir); !maps.Equal(clockBefore, after) {
						t.Fatalf("%s: the agent changed the clock's directory", where)
					}
					waiting := strings.Contains(agentLog.String(), errWaiting.Error())
					if waiting != s.Want.Waiting || !waiting && (code != exitClean) != s.Want.Error {
						t.Fatalf("%s: agent exit %d log %q, error wanted %v waiting wanted %v", where, code, agentLog.String(), s.Want.Error, s.Want.Waiting)
					}
					if runs := tokenRuns() - runsBefore; runs > 1 || waiting && runs > 0 {
						t.Fatalf("%s: the token command ran %d times, waiting %v", where, runs, waiting)
					}
					if w := s.Want.Tokens; w != nil && tokenRuns()-runsBefore != *w {
						t.Fatalf("%s: the token command ran %d times, want %d", where, tokenRuns()-runsBefore, *w)
					}
					if strings.Contains(agentLog.String(), tokenPart) {
						t.Fatalf("%s: the agent logged the token or a part of it", where)
					}
					if s.Page == "words after the reply" {
						time.Sleep(100 * time.Millisecond)
					}
					if strings.Contains(stdLog.String(), tokenPart) {
						t.Fatalf("%s: net/http logged the token or a part of it", where)
					}
					for name, text := range treeOf(t, agentDir) {
						if strings.Contains(text, tokenPart) {
							t.Fatalf("%s: %s holds the token or a part of it", where, name)
						}
					}
					if w := s.Want.LogHas; w != "" && !strings.Contains(agentLog.String(), w) {
						t.Fatalf("%s: agent log %q lacks %q", where, agentLog.String(), w)
					}
					if w := s.Want.LogLacks; w != "" && strings.Count(agentLog.String(), w) > 0 {
						t.Fatalf("%s: agent log holds %q: %q", where, w, agentLog.String())
					}
					if len(agentLog.String()) > 2*tokenErrMax+400 {
						t.Fatalf("%s: agent log of %d bytes: stderr not capped", where, len(agentLog.String()))
					}
				}
				rc.mu.Lock()
				got, early := rc.seen[before:], rc.early
				rc.mu.Unlock()
				if early > 0 {
					t.Fatalf("%s: a request came before the Retry-After the receiver had asked for", where)
				}
				if w := s.Want.Requests; w != nil && len(got) != *w {
					t.Fatalf("%s: the receiver saw %d requests, want %d", where, len(got), *w)
				}
				for _, r := range got {
					if r.method != "POST" || r.path != "/v1/logs" || len(r.header.Values(clockHeader)) != 1 || r.header.Get(clockHeader) != "v1" || r.header.Get("Authorization") != "Bearer "+fixtureToken || r.header.Get("Content-Type") != "application/json" || !r.snap || !r.last {
						t.Fatalf("%s: request %s %s headers %v snapshot %v, asks to close %v", where, r.method, r.path, r.header, r.snap, r.last)
					}
					for j := 1; j < len(r.events); j++ {
						if r.events[j] != r.events[j-1]+1 {
							t.Fatalf("%s: request events %v are not contiguous in seq order", where, r.events)
						}
					}
				}
				if w := s.Want.Sent; w != nil {
					var sent []int64
					if len(got) > 0 {
						sent = got[len(got)-1].events
					}
					if span(sent) != span(expandSeqs(*w)) {
						t.Fatalf("%s: sent %s, want %s", where, span(sent), span(expandSeqs(*w)))
					}
				}
				d, _, _ := loadDelivery(agentDir, epoch)
				if w := s.Want.Acked; w != nil && d.Acked != *w {
					t.Fatalf("%s: acked %d, want %d", where, d.Acked, *w)
				}
				if w := s.Want.Failures; w != nil && d.Failures != *w {
					t.Fatalf("%s: failures %d, want %d (%s)", where, d.Failures, *w, d.LastError)
				}
				if w := s.Want.BatchMax; w != nil && d.BatchMax != *w {
					t.Fatalf("%s: batch_max %d, want %d", where, d.BatchMax, *w)
				}
				if w := s.Want.Conflict; w != nil && (d.Conflict != "") != *w {
					t.Fatalf("%s: conflict %q, want %v", where, d.Conflict, *w)
				}
				if !s.NoPrune {
					if _, err := c.takeAck(box, epoch); err != nil {
						t.Fatalf("%s: the clock could not take the ack: %s", where, logs.String())
					}
				}
				if w := s.Want.Kept; w != nil {
					if got, _ := box.seqs(); span(got) != span(expandSeqs(*w)) {
						t.Fatalf("%s: outbox keeps %s, want %s", where, span(got), span(expandSeqs(*w)))
					}
				}
				cur := model.cursorOf(clockStream, epoch)
				if w := s.Want.Applied; w != nil && cur.applied != *w {
					t.Fatalf("%s: receiver applied %d, want %d", where, cur.applied, *w)
				}
				if w := s.Want.Stored; w != nil && span(model.stored(clockStream, epoch)) != span(expandSeqs(*w)) {
					t.Fatalf("%s: receiver stores %s, want %s", where, span(model.stored(clockStream, epoch)), span(expandSeqs(*w)))
				}
			}
		})
	}
}

func mustParse(t *testing.T, raw []byte) rcvRequest {
	t.Helper()
	req, bad := parseClockWire(raw)
	if bad != "" {
		t.Fatal(bad)
	}
	return req
}

func span(seqs []int64) string {
	if len(seqs) == 0 {
		return "[]"
	}
	var parts []string
	start := seqs[0]
	for i := 1; i <= len(seqs); i++ {
		if i < len(seqs) && seqs[i] == seqs[i-1]+1 {
			continue
		}
		if start == seqs[i-1] {
			parts = append(parts, fmt.Sprint(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, seqs[i-1]))
		}
		if i < len(seqs) {
			start = seqs[i]
		}
	}
	return "[" + strings.Join(parts, " ") + "]"
}
