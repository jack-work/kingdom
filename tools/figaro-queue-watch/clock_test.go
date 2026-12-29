package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type rosterFixture struct {
	Forms  json.RawMessage `json:"forms"`
	People json.RawMessage `json:"people"`
	Rounds json.RawMessage `json:"rounds"`
}

type clockWant struct {
	Exit          int               `json:"exit"`
	Open          []string          `json:"open"`
	Resolve       []string          `json:"resolve"`
	Conditions    *[]string         `json:"conditions"`
	Sources       map[string]string `json:"sources"`
	Counts        map[string]int    `json:"counts"`
	Delivered     *[]string         `json:"delivered"`
	SinkError     bool              `json:"sink_error"`
	NewEpoch      bool              `json:"new_epoch"`
	EventsThrough *int64            `json:"events_through"`
	Acked         *int64            `json:"acked"`
	Kept          *[]int64          `json:"kept"`
	Rebuilt       bool              `json:"rebuilt"`
	SnapshotOpen  *[]string         `json:"snapshot_open"`
	ReceiverGap   *bool             `json:"receiver_gap"`
	Sends         *int              `json:"sends"`
	Waiting       bool              `json:"waiting"`
	Failures      *int              `json:"failures"`
	Conflict      *bool             `json:"conflict"`
}

type sinkRefusal struct {
	Status int    `json:"status"`
	RetryS int    `json:"retry_s"`
	Msg    string `json:"msg"`
}

type clockStep struct {
	At         time.Time                  `json:"at"`
	Queues     map[string]json.RawMessage `json:"queues"`
	Roster     *rosterFixture             `json:"roster"`
	Fail       []string                   `json:"fail"`
	SinkDown   bool                       `json:"sink_down"`
	AckLag     int64                      `json:"ack_lag"`
	AckEpoch   string                     `json:"ack_epoch"`
	AckOver    bool                       `json:"ack_over"`
	LostReply  bool                       `json:"lost_reply"`
	Refuse     *sinkRefusal               `json:"sink_refuse"`
	AgentSkips bool                       `json:"agent_skips"`
	SinkReset  bool                       `json:"sink_reset"`
	LoseStatus bool                       `json:"lose_status"`
	Stale      bool                       `json:"stale_status"`
	Corrupt    string                     `json:"corrupt_status"`
	LoseOutbox bool                       `json:"lose_outbox"`
	LoseAck    bool                       `json:"lose_delivery"`
	CorruptAck string                     `json:"corrupt_delivery"`
	CorruptMid string                     `json:"corrupt_delivery_before_agent"`
	LoseEpoch  bool                       `json:"lose_epoch"`
	LoseEvent  int64                      `json:"lose_event"`
	PutBack    bool                       `json:"put_event_back"`
	Moves      int                        `json:"version_moves"`
	Writers    map[string]fixtureWriter   `json:"writers"`
	Owners     map[string][]string        `json:"owner_logs"`
	Tops       map[string]json.RawMessage `json:"tops"`
	Failover   *string                    `json:"failover_status"`
	Seats      json.RawMessage            `json:"seats"`
	LoseSeats  bool                       `json:"lose_seats"`
	LogFail    bool                       `json:"log_fail"`
	Want       clockWant                  `json:"want"`
}

type fixtureWriter struct {
	Aria      string    `json:"aria"`
	At        string    `json:"at"`
	Roles     *[]string `json:"roles"`
	Rewritten bool      `json:"rewritten"`
	Gone      bool      `json:"gone"`
}

type clockScenario struct {
	Name    string      `json:"name"`
	Sink    bool        `json:"sink"`
	Watched bool        `json:"failover_watched"`
	Backlog int         `json:"backlog"`
	Ticks   []clockStep `json:"ticks"`
}

type clockFixture struct {
	Manifest  manifest        `json:"manifest"`
	Seats     json.RawMessage `json:"seats"`
	Roster    rosterFixture   `json:"roster"`
	Scenarios []clockScenario `json:"scenarios"`
}

type fixtureReader struct {
	m       manifest
	roster  rosterFixture
	queues  map[string]json.RawMessage
	fail    []string
	moves   int
	clock   uint64
	writers map[string]fixtureWriter
	owners  map[string][]string
	logFail bool
	tops    map[string]json.RawMessage
}

func (f *fixtureReader) Log(_ context.Context, id, path string) ([]byte, error) {
	if f.logFail {
		return nil, errors.New("figaro: form log: daemon unreachable")
	}
	for _, q := range f.m.Queues {
		if q.Form != id {
			continue
		}
		var form map[string]struct {
			Owner    *string                  `json:"owner"`
			Receipts map[string]receiptRecord `json:"receipts"`
		}
		if err := json.Unmarshal(f.queues[q.Name], &form); err != nil {
			return nil, err
		}
		var entry, rn string
		if _, err := fmt.Sscanf(strings.ReplaceAll(path, ".", " "), "queue %s owner", &entry); err == nil && path == ownerKey(entry) {
			if owners, ok := f.owners[q.Name+"/"+entry]; ok {
				return ownerLogLines(entry, owners), nil
			}
			if o := form[entry].Owner; o != nil {
				return ownerLogLines(entry, []string{*o}), nil
			}
			return nil, nil
		}
		if _, err := fmt.Sscanf(strings.ReplaceAll(path, ".", " "), "queue %s receipts %s", &entry, &rn); err != nil {
			return nil, err
		}
		by := form[entry].Receipts[rn].By
		w := f.writers[q.Name+"/"+entry+"/"+rn]
		if w.Gone {
			return nil, nil
		}
		roles := []string{by.Role}
		if w.Roles != nil {
			roles = *w.Roles
		}
		var held []map[string]string
		for _, id := range roles {
			held = append(held, map[string]string{"id": id, "name": "role " + id})
		}
		rec := map[string]any{"version": 3, "at": cmp.Or(w.At, "2026-12-20T12:00:00Z"), "by": map[string]any{"principal": "user:1000", "aria": cmp.Or(w.Aria, by.Aria)}, "patch": map[string]any{}}
		if w.At == "-" {
			delete(rec, "at")
		}
		if held != nil {
			rec["by"].(map[string]any)["roles"] = held
		}
		line, _ := json.Marshal(rec)
		out := append(line, '\n')
		if w.Rewritten {
			rec["version"] = 9
			again, _ := json.Marshal(rec)
			out = append(append(out, again...), '\n')
		}
		return out, nil
	}
	return nil, fmt.Errorf("figaro: form %s not found", id)
}

func (f *fixtureReader) Version(_ context.Context, id string) (uint64, error) {
	for _, q := range f.m.Queues {
		if q.Form == id {
			if err := f.failing(q.Name); err != nil {
				return 0, err
			}
		}
	}
	if f.moves > 0 {
		f.moves--
		f.clock++
	}
	return f.clock, nil
}

func (f *fixtureReader) failing(source string) error {
	if slices.Contains(f.fail, source) {
		return errors.New("figaro: daemon unreachable")
	}
	return nil
}

func (f *fixtureReader) Forms(context.Context) ([]byte, error) {
	return f.roster.Forms, f.failing(rosterSource)
}

func (f *fixtureReader) Arias(context.Context) ([]byte, error) {
	return f.roster.People, f.failing(rosterSource)
}

func (f *fixtureReader) Provider(context.Context) ([]byte, error) {
	return []byte(`{"rounds":` + string(f.roster.Rounds) + `}`), f.failing(providerSource)
}

func (f *fixtureReader) Form(_ context.Context, id string) ([]byte, error) {
	for _, q := range f.m.Queues {
		if q.Form != id {
			continue
		}
		if err := f.failing(q.Name); err != nil {
			return nil, err
		}
		body, ok := f.queues[q.Name]
		if !ok {
			return nil, fmt.Errorf("figaro: form %s not found", id)
		}
		if top, ok := f.tops[q.Name]; ok {
			return []byte(`{"queue":` + string(body) + `,` + strings.TrimPrefix(string(top), "{")), nil
		}
		return []byte(`{"queue":` + string(body) + `}`), nil
	}
	return nil, fmt.Errorf("figaro: form %s not found", id)
}

type fakeSink struct {
	down      bool
	lag       int64
	epoch     string
	overshot  bool
	lostReply bool
	reset     bool
	refuse    *sinkRefusal
	calls     int
	got       []string
	sent      []transition
	snaps     []int64
	last      *snapshot
	stored    map[string]map[int64]string
	applied   map[string]int64
}

func (s *fakeSink) Send(_ context.Context, snap *snapshot, batch []transition) (position, error) {
	s.calls++
	if s.down {
		return position{}, errors.New("sink down")
	}
	if r := s.refuse; r != nil {
		return position{}, &refusal{status: r.Status, retry: time.Duration(r.RetryS) * time.Second, msg: cmp.Or(r.Msg, "refused by the fixture")}
	}
	if n := len(batch) + map[bool]int{true: 1}[snap != nil]; n > requestRecordMax {
		return position{}, fmt.Errorf("400 %d records, figscope takes at most %d", n, requestRecordMax)
	}
	if snap != nil {
		if n := otlpRecordSize(snap.Epoch, snap.Seq, "snapshot", snap); n > recordByteMax {
			return position{}, fmt.Errorf("400 snapshot record of %d bytes, figscope takes at most %d", n, recordByteMax)
		}
	}
	for _, t := range batch {
		if n := otlpRecordSize(t.Epoch, t.Seq, "event", t); n > recordByteMax {
			return position{}, fmt.Errorf("400 event record of %d bytes, figscope takes at most %d", n, recordByteMax)
		}
	}
	if snap != nil {
		s.snaps, s.last = append(s.snaps, snap.Seq), snap
	}
	for _, t := range batch {
		s.got = append(s.got, t.Key+" "+t.Transition)
	}
	s.sent = append(s.sent, batch...)
	if s.stored == nil || s.reset {
		s.stored, s.applied = map[string]map[int64]string{}, map[string]int64{}
	}
	epoch := snap.Epoch
	if len(batch) > 0 {
		epoch = batch[0].Epoch
	}
	if s.stored[epoch] == nil {
		s.stored[epoch] = map[int64]string{}
	}
	for _, t := range batch {
		if old, ok := s.stored[t.Epoch][t.Seq]; ok && old != t.Key+" "+t.Transition {
			return position{}, fmt.Errorf("409 clock seq %d reused", t.Seq)
		}
	}
	for _, t := range batch[:max(0, int64(len(batch))-s.lag)] {
		s.stored[t.Epoch][t.Seq] = t.Key + " " + t.Transition
	}
	for {
		if _, ok := s.stored[epoch][s.applied[epoch]+1]; !ok {
			break
		}
		s.applied[epoch]++
	}
	if s.lostReply {
		return position{}, errors.New("reply lost after commit")
	}
	ack := position{Epoch: cmp.Or(s.epoch, epoch), Seq: s.applied[epoch]}
	if s.overshot && len(batch) > 0 {
		ack.Seq = batch[len(batch)-1].Seq + 1
	}
	return ack, nil
}

func (s *fakeSink) gap(epoch string) bool {
	for seq := range s.stored[epoch] {
		if seq > s.applied[epoch] {
			return true
		}
	}
	return false
}

func otlpRecordSize(epoch string, seq int64, kind string, body any) int {
	raw, _ := json.Marshal(body)
	attrs := map[string]any{"clock.stream": "merlin", "clock.epoch": epoch, "clock.seq": seq, "clock.kind": kind}
	if kind == "event" {
		attrs["clock.event_id"] = fmt.Sprintf("%s-%d", epoch, seq)
	}
	rec, _ := json.Marshal(map[string]any{"body": string(raw), "attrs": attrs, "t_ns": int64(1798000000000000000)})
	return len(rec)
}

func loadClockFixture(t *testing.T) clockFixture {
	t.Helper()
	f := readClockFixture(t, "clock.json")
	f.Scenarios = append(f.Scenarios, readClockFixture(t, "receipts.json").Scenarios...)
	return f
}

func readClockFixture(t *testing.T, name string) clockFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var f clockFixture
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

func sortedOrEmpty(v []string) []string {
	out := slices.Clone(v)
	slices.Sort(out)
	if out == nil {
		out = []string{}
	}
	return out
}

func TestClockFixtures(t *testing.T) {
	f := loadClockFixture(t)
	for _, sc := range f.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			dir := t.TempDir()
			seats := filepath.Join(t.TempDir(), "role-seats.json")
			if err := os.WriteFile(seats, f.Seats, 0o600); err != nil {
				t.Fatal(err)
			}
			reader := &fixtureReader{m: f.Manifest, roster: f.Roster, queues: map[string]json.RawMessage{}}
			snk := &fakeSink{}
			backlog := cmp.Or(sc.Backlog, backlogCap)
			box := outbox{dir: filepath.Join(dir, "outbox")}
			failover := ""
			if sc.Watched {
				failover = t.TempDir()
			}
			deliver := ""
			if sc.Sink {
				deliver = filepath.Join(t.TempDir(), "deliver")
			}
			post := courier{box: box, status: filepath.Join(dir, "status.json"), state: deliver, sink: snk}
			var lastEpoch string
			var prevThrough, prevSeq int64
			var beforeLast, lostEvent []byte
			var lostSeq int64
			for i, step := range sc.Ticks {
				maps.Copy(reader.queues, step.Queues)
				if step.Roster != nil {
					reader.roster = *step.Roster
				}
				reader.fail, reader.moves, reader.writers, reader.owners, reader.logFail, reader.tops = step.Fail, step.Moves, step.Writers, step.Owners, step.LogFail, step.Tops
				if step.Seats != nil {
					if err := os.WriteFile(seats, step.Seats, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if step.Failover != nil {
					if err := os.WriteFile(filepath.Join(failover, "status.json"), []byte(*step.Failover), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if step.LoseSeats {
					os.Remove(seats)
				}
				current, _ := os.ReadFile(filepath.Join(dir, "status.json"))
				if step.Stale {
					if err := os.WriteFile(filepath.Join(dir, "status.json"), beforeLast, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				beforeLast = current
				if step.LoseStatus {
					os.Remove(filepath.Join(dir, "status.json"))
				}
				if step.LoseEpoch {
					os.Remove(box.epochPath())
				}
				if step.LoseOutbox {
					os.RemoveAll(box.dir)
				}
				if step.LoseAck {
					if err := os.Remove(deliveryPath(deliver)); err != nil {
						t.Fatal(err)
					}
				}
				if step.CorruptAck != "" {
					if err := os.WriteFile(deliveryPath(deliver), []byte(step.CorruptAck), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if step.PutBack {
					if err := os.WriteFile(box.eventPath(lostSeq), lostEvent, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if step.LoseEvent != 0 {
					lostSeq = step.LoseEvent
					lostEvent, _ = os.ReadFile(box.eventPath(lostSeq))
					if err := os.Remove(box.eventPath(step.LoseEvent)); err != nil {
						t.Fatal(err)
					}
				}
				if step.Corrupt != "" {
					if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(step.Corrupt), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				asideBefore, _ := filepath.Glob(filepath.Join(dir, "status.json.corrupt-*"))
				before, _ := box.seqs()
				var logs bytes.Buffer
				c := &clock{read: reader, dir: dir, delivery: deliver, failover: failover, seats: seats, host: "testhost", backlog: backlog, now: func() time.Time { return step.At }, log: log.New(&logs, "", 0)}
				code := c.tick(context.Background(), f.Manifest, 0)
				where := fmt.Sprintf("tick %d (%s)", i, step.At.Format(time.TimeOnly))
				if code != step.Want.Exit {
					t.Fatalf("%s: exit %d, want %d; log %q", where, code, step.Want.Exit, logs.String())
				}
				st, found, err := loadStatus(filepath.Join(dir, "status.json"))
				if err != nil || !found {
					t.Fatalf("%s: status %v, found %v", where, err, found)
				}
				if !sc.Sink {
					agentOffWritesTheBaseFiles(t, where, dir)
				}
				asideAfter, _ := filepath.Glob(filepath.Join(dir, "status.json.corrupt-*"))
				if aside, want := len(asideAfter)-len(asideBefore), min(len(step.Corrupt), 1); aside != want {
					t.Fatalf("%s: %d status files set aside, want %d", where, aside, want)
				}
				if aside := slices.DeleteFunc(asideAfter, func(p string) bool { return slices.Contains(asideBefore, p) }); len(aside) == 1 {
					if raw, _ := os.ReadFile(aside[0]); string(raw) != step.Corrupt {
						t.Fatalf("%s: set aside %q, want the corrupt bytes %q", where, raw, step.Corrupt)
					}
				}
				if step.Want.Rebuilt {
					for name, v := range st.Sources {
						if v != "unknown" {
							t.Fatalf("%s: source %s is %s on a rebuild tick", where, name, v)
						}
					}
					if len(st.Sources) != 4+len(f.Manifest.Queues) {
						t.Fatalf("%s: sources %v on a rebuild tick", where, st.Sources)
					}
				}
				var opens, resolves []string
				for _, line := range strings.Split(logs.String(), "\n") {
					rest, ok := strings.CutPrefix(line, "would alert: ")
					if !ok {
						continue
					}
					key, kind, _ := strings.Cut(rest, " ")
					if kind == opened {
						opens = append(opens, key)
					} else {
						resolves = append(resolves, key)
					}
				}
				after, _ := box.seqs()
				for _, seq := range after {
					if slices.Contains(before, seq) {
						continue
					}
					ev, err := box.event(seq)
					if err != nil {
						t.Fatal(err)
					}
					if ev.Epoch != st.Epoch || ev.Tick != st.Seq || !ev.At.Equal(step.At) || !strings.Contains(logs.String(), "would alert: "+ev.Key+" "+ev.Transition+"\n") {
						t.Fatalf("%s: event %d %+v does not match tick %d of epoch %s or the log %q", where, seq, ev, st.Seq, st.Epoch, logs.String())
					}
				}
				fresh := slices.DeleteFunc(slices.Clone(after), func(seq int64) bool { return slices.Contains(before, seq) })
				for i, seq := range fresh {
					if seq != st.EventsThrough-int64(len(fresh)-1-i) {
						t.Fatalf("%s: new outbox seqs %v do not end contiguous at %d", where, fresh, st.EventsThrough)
					}
				}
				if !slices.Equal(sortedOrEmpty(opens), sortedOrEmpty(step.Want.Open)) || !slices.Equal(sortedOrEmpty(resolves), sortedOrEmpty(step.Want.Resolve)) {
					t.Fatalf("%s: opened %v resolved %v, want %v and %v", where, opens, resolves, step.Want.Open, step.Want.Resolve)
				}
				if w := step.Want.Conditions; w != nil {
					var keys []string
					for _, c := range st.Conditions {
						keys = append(keys, c.Key)
					}
					if !slices.Equal(sortedOrEmpty(keys), sortedOrEmpty(*w)) {
						t.Fatalf("%s: conditions %v, want %v", where, keys, *w)
					}
				}
				for name, want := range step.Want.Sources {
					if st.Sources[name] != want {
						t.Fatalf("%s: source %s is %q, want %q", where, name, st.Sources[name], want)
					}
				}
				for name, want := range step.Want.Counts {
					if st.Counts[name] != want {
						t.Fatalf("%s: count %s is %d, want %d (%v)", where, name, st.Counts[name], want, st.Counts)
					}
				}
				if st.Schema != statusSchema || st.Host != "testhost" || !st.CompletedAt.Equal(step.At) || st.Seq != prevSeq+1 {
					t.Fatalf("%s: status header %+v after seq %d", where, st, prevSeq)
				}
				prevSeq = st.Seq
				if !step.Want.NewEpoch && st.EventsThrough-prevThrough != int64(len(opens)+len(resolves)) {
					t.Fatalf("%s: events_through moved %d -> %d for %d events", where, prevThrough, st.EventsThrough, len(opens)+len(resolves))
				}
				prevThrough = st.EventsThrough
				if w := step.Want.EventsThrough; w != nil && st.EventsThrough != *w {
					t.Fatalf("%s: events_through %d, want %d", where, st.EventsThrough, *w)
				}
				if i > 0 && (st.Epoch != lastEpoch) != step.Want.NewEpoch {
					t.Fatalf("%s: epoch %s after %s, new epoch wanted: %v", where, st.Epoch, lastEpoch, step.Want.NewEpoch)
				}
				lastEpoch = st.Epoch
				if !sc.Sink {
					continue
				}
				if step.AgentSkips {
					continue
				}
				snk.down, snk.lag, snk.epoch, snk.overshot, snk.lostReply, snk.reset, snk.refuse, snk.calls, snk.got, snk.snaps = step.SinkDown, step.AckLag, step.AckEpoch, step.AckOver, step.LostReply, step.SinkReset, step.Refuse, 0, nil, nil
				post.now = func() time.Time { return step.At }
				if step.CorruptMid != "" {
					if err := os.WriteFile(deliveryPath(deliver), []byte(step.CorruptMid), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				err = post.flush(context.Background())
				if waiting := errors.Is(err, errWaiting); waiting != step.Want.Waiting || !waiting && (err != nil) != step.Want.SinkError {
					t.Fatalf("%s: courier %v, error wanted: %v, waiting wanted: %v", where, err, step.Want.SinkError, step.Want.Waiting)
				}
				if bad := step.CorruptAck + step.CorruptMid; bad != "" {
					copies, _ := filepath.Glob(deliveryPath(deliver) + "*")
					if raw, _ := os.ReadFile(deliveryPath(deliver) + ".corrupt"); string(raw) != bad || len(copies) != 2 {
						t.Fatalf("%s: set aside %q beside %v, want %q in one kept copy", where, raw, copies, bad)
					}
				}
				if w := step.Want.Sends; w != nil && snk.calls != *w {
					t.Fatalf("%s: the courier sent %d requests, want %d", where, snk.calls, *w)
				}
				if dl, _, _ := loadDelivery(deliver, st.Epoch); step.Want.Failures != nil && dl.Failures != *step.Want.Failures || step.Want.Conflict != nil && (dl.Conflict != "") != *step.Want.Conflict {
					t.Fatalf("%s: delivery record %+v, want failures %v conflict %v", where, dl, step.Want.Failures, step.Want.Conflict)
				}
				if step.LoseEvent != 0 && (err == nil || !strings.Contains(err.Error(), "refusing to send a hole") || len(snk.got)+len(snk.snaps) != 0) {
					t.Fatalf("%s: flush over a lost event: %v, sent %v and snapshots %v", where, err, snk.got, snk.snaps)
				}
				if _, err := c.takeAck(box, st.Epoch); err != nil {
					t.Fatalf("%s: the clock could not take the ack; log %q", where, logs.String())
				}
				if want := []int64{st.Seq}; !step.SinkDown && step.LoseEvent == 0 && step.Refuse == nil && (step.Want.Sends == nil || *step.Want.Sends > 0) && !slices.Equal(snk.snaps, want) {
					t.Fatalf("%s: snapshots sent %v, want %v: every flush carries the tick's snapshot", where, snk.snaps, want)
				}
				if w := step.Want.SnapshotOpen; w != nil {
					var keys []string
					for _, o := range snk.last.Open {
						keys = append(keys, o.Key)
					}
					if snk.last.Epoch != st.Epoch || !snk.last.CompletedAt.Equal(step.At) || !slices.Equal(sortedOrEmpty(keys), sortedOrEmpty(*w)) {
						t.Fatalf("%s: snapshot %+v, want epoch %s at %s open %v", where, snk.last, st.Epoch, step.At, *w)
					}
				}
				if w := step.Want.Delivered; w != nil && !reflect.DeepEqual(append([]string{}, snk.got...), append([]string{}, *w...)) {
					t.Fatalf("%s: delivered %v, want %v", where, snk.got, *w)
				}
				if w := step.Want.ReceiverGap; w != nil && snk.gap(st.Epoch) != *w {
					t.Fatalf("%s: receiver holds a gap: %v, want %v (stored %v applied %d)", where, !*w, *w, snk.stored[st.Epoch], snk.applied[st.Epoch])
				}
				if w := step.Want.Acked; w != nil {
					if got, _ := post.acked(st.Epoch); got.Seq != *w {
						t.Fatalf("%s: acked through %d, want %d", where, got.Seq, *w)
					}
				}
				if w := step.Want.Kept; w != nil {
					if got, _ := box.seqs(); !slices.Equal(append([]int64{}, got...), *w) {
						t.Fatalf("%s: outbox keeps %v, want %v", where, got, *w)
					}
				}
			}
		})
	}
}

var baseStatusKeys = []string{"completed_at", "conditions", "counts", "epoch", "events_through", "host", "receipts", "schema", "seq", "sources"}

func agentOffWritesTheBaseFiles(t *testing.T, where, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(top)); !slices.Equal(keys, baseStatusKeys) {
		t.Fatalf("%s: with the agent off status.json holds %v, want the base set %v", where, keys, baseStatusKeys)
	}
	var counts map[string]int
	if err := json.Unmarshal(top["counts"], &counts); err != nil {
		t.Fatal(err)
	}
	for name := range counts {
		if strings.HasPrefix(name, "delivery.") {
			t.Fatalf("%s: with the agent off status.json counts %s", where, name)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "outbox"))
	for _, e := range entries {
		if !slices.Contains([]string{"epoch", "tick", "events"}, e.Name()) {
			t.Fatalf("%s: with the agent off the outbox holds %s", where, e.Name())
		}
	}
	for _, name := range []string{"pruned", "acked.json", "ack-regressed.json"} {
		if _, err := os.Stat(filepath.Join(dir, "outbox", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: with the agent off outbox/%s exists", where, name)
		}
	}
}

var clockReadVerbs = [][]string{{"form", "show"}, {"form", "ls"}, {"list"}, {"doctor", "provider"}, {"form", "log"}}

func readOnlyCall(args []string) bool {
	if !slices.Contains(args, "-j") {
		return false
	}
	for _, verb := range clockReadVerbs {
		if len(args) >= len(verb) && slices.Equal(args[:len(verb)], verb) {
			return true
		}
	}
	return false
}

func TestReadOnlyCallRefusesEveryOtherVerb(t *testing.T) {
	for _, args := range [][]string{{"send", "-f", "--id", "@0000000a", "--", "hi"}, {"set", "--id", "@0000000a", "k", "v"}, {"new", "-j", "--", "hi"}, {"decide", "-j", "--", "q"}, {"form", "show", "--id", "@000000b1"}, {"form", "set", "-j"}, {"state", "set", "k", "v"}} {
		if readOnlyCall(args) {
			t.Fatalf("%v passed the allowlist", args)
		}
	}
	for _, args := range [][]string{{"form", "show", "--id", "@000000b1", "-j"}, {"form", "ls", "-j"}, {"list", "-j"}, {"doctor", "provider", "-j", "-c", "200"}, {"form", "log", "--id", "@000000b1", "-j"}} {
		if !readOnlyCall(args) {
			t.Fatalf("%v failed the allowlist", args)
		}
	}
}

type stubFigaro struct {
	dir, manifest, state string
}

const cedarR1 = `{"v":1,"rev":1,"event":"ev-1","type":"move","stage":"claimed","attempt":1,"by":{"role":"@0000000a","aria":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"owner":"@0000000a","at":"2026-03-01T00:00:00Z","due":"2999-01-01T00:00:00Z","evidence":[]}`

func newStubFigaro(t *testing.T) stubFigaro {
	t.Helper()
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
	t.Setenv(noSelfSpawn, "")
	os.Unsetenv(noSelfSpawn)
	f := loadClockFixture(t)
	m, _ := json.Marshal(f.Manifest)
	files := map[string]string{
		"roles.json":      string(m),
		"role-seats.json": string(f.Seats),
		"form-ls.json":    string(f.Roster.Forms),
		"list.json":       string(f.Roster.People),
		"provider.json":   `{"rounds":[]}`,
		"@000000b1.json":  `{"queue":{"amber":{"state":"claimed","claimed_by":"Pilot"},"birch":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a1","lease_until":"2020-01-01T00:00:00Z"}},"cedar":{"state":"posted","owner":"Pilot","receipt":` + cedarR1 + `,"receipts":{"r1":` + cedarR1 + `}}}}`,
		"@000000b2.json":  `{"queue":{}}`,
		"@0000000a.json":  `{"name":"Pilot"}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return stubFigaro{dir: dir, manifest: filepath.Join(dir, "roles.json"), state: filepath.Join(dir, "state")}
}

func (s stubFigaro) run(args ...string) (int, string) {
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"--manifest", s.manifest, "--state", s.state}, args...), reach{filepath.Join(s.dir, "figaro"), "http://127.0.0.1:1/nobody"}, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func (s stubFigaro) calls(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.dir, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var c fakeCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		if c.Env[noSelfSpawn] != "1" {
			t.Fatalf("figaro %v ran without %s=1 while the environment omits it: it could start a daemon", c.Args, noSelfSpawn)
		}
		out = append(out, c.Args)
	}
	return out
}

func (s stubFigaro) outboxEvents(t *testing.T) []int64 {
	t.Helper()
	seqs, err := outbox{dir: filepath.Join(s.state, "outbox")}.seqs()
	if err != nil {
		t.Fatal(err)
	}
	return seqs
}

func TestClockCallsOnlyReadVerbsAndARestartDoesNotReopen(t *testing.T) {
	s := newStubFigaro(t)
	code, out := s.run("--clock")
	if code != exitClean || !strings.Contains(out, "would alert: work/amber/malformed_claim open") || !strings.Contains(out, "would alert: work/birch/expired_lease open") {
		t.Fatalf("first run: %d %q", code, out)
	}
	if got := s.outboxEvents(t); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("outbox after the first run: %v", got)
	}
	code, out = s.run("--clock")
	if code != exitClean || strings.Contains(out, "would alert") {
		t.Fatalf("second run, a new process on the same state: %d %q", code, out)
	}
	if got := s.outboxEvents(t); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("outbox after the restart: %v", got)
	}
	calls := s.calls(t)
	if len(calls) != 22 {
		t.Fatalf("%d calls over two runs, want 22: %v", len(calls), calls)
	}
	for i, key := range []string{"queue.cedar.owner", "queue.cedar.receipts.r1"} {
		logRead := []string{"form", "log", "@000000b1", "-k", key, "-n", "1000", "-j"}
		if !slices.Equal(calls[10+i], logRead) || slices.ContainsFunc(calls[12:], func(c []string) bool { return slices.Equal(c, logRead) }) {
			t.Fatalf("log reads %v, want %v once after the first tick's queue reads: its unverifiable answer is remembered", calls, logRead)
		}
	}
	pointer := []string{"form", "show", "--id", "@0000000a", "-j"}
	for i, args := range calls {
		if !readOnlyCall(args) {
			t.Fatalf("the clock ran figaro %v", args)
		}
		if slices.Equal(args[:2], []string{"form", "show"}) && !slices.Contains(args, "--version") && !slices.Equal(args, pointer) {
			if i == 0 || i+1 == len(calls) || !slices.Equal(calls[i-1], append(slices.Clone(args[:4]), "--version", "-j")) || !slices.Equal(calls[i+1], calls[i-1]) {
				t.Fatalf("state read %v is not between two version reads", args)
			}
		}
	}
	st, _, err := loadStatus(filepath.Join(s.state, "status.json"))
	if err != nil || st.Seq != 2 || st.EventsThrough != 2 || len(st.Conditions) != 2 || st.Counts["receipts.judged"] != 1 || st.Counts["receipts.unverified"] != 2 {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestClockSurvivesADeadModelRoute(t *testing.T) {
	s := newStubFigaro(t)
	t.Setenv("FAKE_FIGARO_FAIL", "1")
	code, out := s.run("--clock")
	if code != exitFault || strings.Contains(out, "would alert") {
		t.Fatalf("%d %q", code, out)
	}
	st, _, err := loadStatus(filepath.Join(s.state, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"roster": "unknown", "provider": "unknown", "manifest": "ok", "role-seats": "ok", "work": "unknown", "side": "unknown", "august-pilot": "unknown"}
	if !maps.Equal(st.Sources, want) || len(st.Conditions) != 0 || st.Seq != 1 {
		t.Fatalf("status %+v", st)
	}
	for _, args := range s.calls(t) {
		if !readOnlyCall(args) {
			t.Fatalf("with the route down the clock ran figaro %v", args)
		}
	}
	if got := s.outboxEvents(t); len(got) != 0 {
		t.Fatalf("outbox %v", got)
	}
}

func TestClockFlagsExcludeTheOtherModes(t *testing.T) {
	s := newStubFigaro(t)
	for _, extra := range []string{"--health", "--dry-run"} {
		if code, _ := s.run("--clock", extra); code != exitUsage {
			t.Fatalf("--clock %s exited %d", extra, code)
		}
	}
	if _, err := os.Stat(filepath.Join(s.dir, "calls.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused flag set still called figaro")
	}
}

func TestARequestStaysInsideFigscopesLimits(t *testing.T) {
	sources := map[string]string{"manifest": "ok", "role-seats": "ok", "roster": "unknown", "provider": "ok",
		"backend-handoff": "ok", "frontend-handoff": "ok", "figaro-handoff": "ok", "deploy": "ok", "inspector": "unknown"}
	for _, row := range []struct {
		name            string
		events, open    int
		firstFlush      int
		truncated       bool
		snapshotEntries int
	}{
		{name: "1999 events ride with the snapshot: 2000 records", events: 1999, open: 1, firstFlush: 1999, snapshotEntries: 1},
		{name: "2000 events: 1999 ride with the snapshot, the last waits for the next flush", events: 2000, open: 1, firstFlush: 1999, snapshotEntries: 1},
		{name: "2 open conditions fit whole", events: 2, open: 2, firstFlush: 2, snapshotEntries: 2},
		{name: "13 open conditions: the snapshot is truncated and counts and digests all 13", events: 13, open: 13, firstFlush: 13, truncated: true},
		{name: "300 open conditions: still one record", events: 300, open: 300, firstFlush: 300, truncated: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			box := outbox{dir: filepath.Join(dir, "outbox")}
			now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
			var moves []transition
			var conds []condition
			for i := range row.events {
				key := fmt.Sprintf("backend-handoff/entry-%04d/malformed_claim", i)
				moves = append(moves, transition{Key: key, Queue: "backend-handoff", Entry: fmt.Sprintf("entry-%04d", i), Condition: "malformed_claim", Transition: opened})
				if i < row.open {
					conds = append(conds, condition{Key: key, Condition: "malformed_claim", Queue: "backend-handoff", FirstSeen: now, LastSeen: now})
				}
			}
			if _, err := box.append(moves, 1, now); err != nil {
				t.Fatal(err)
			}
			head, err := box.head()
			if err != nil {
				t.Fatal(err)
			}
			st := status{Schema: statusSchema, Host: "merlin", CompletedAt: now, Seq: 1, Epoch: head.Epoch, EventsThrough: head.Seq, Sources: sources, Conditions: conds}
			if err := writeJSONAtomic(filepath.Join(dir, "status.json"), st); err != nil {
				t.Fatal(err)
			}
			snk := &fakeSink{}
			post := courier{box: box, status: filepath.Join(dir, "status.json"), state: filepath.Join(dir, "deliver"), sink: snk}
			if err := post.flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(snk.got) != row.firstFlush || snk.last == nil {
				t.Fatalf("first flush delivered %d events, want %d", len(snk.got), row.firstFlush)
			}
			s := snk.last
			if s.OpenCount != row.open || s.Truncated != row.truncated || len(s.OpenDigest) != 64 {
				t.Fatalf("snapshot open_count %d truncated %v digest %q", s.OpenCount, s.Truncated, s.OpenDigest)
			}
			if !row.truncated && len(s.Open) != row.snapshotEntries || row.truncated && (len(s.Open) == 0 || len(s.Open) >= row.open) {
				t.Fatalf("snapshot lists %d of %d open", len(s.Open), row.open)
			}
			snk.got = nil
			if err := post.flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(snk.got) != row.events-row.firstFlush {
				t.Fatalf("second flush delivered %d events, want %d", len(snk.got), row.events-row.firstFlush)
			}
			if got, _ := post.acked(head.Epoch); got.Seq != int64(row.events) {
				t.Fatalf("acked %d, want %d", got.Seq, row.events)
			}
		})
	}
}

func TestTheFakeSinkRefusesARecordOverFigscopesLimitOnly(t *testing.T) {
	epoch := strings.Repeat("e", 32)
	snap := &snapshot{Host: "merlin", Epoch: epoch, Seq: 1, Sources: map[string]string{}, Open: []openCondition{}}
	event := func(n int) transition {
		return transition{Epoch: epoch, Seq: 1, Tick: 1, Key: "work/pad/malformed_claim", Queue: "work", Entry: strings.Repeat("x", n), Condition: "malformed_claim", Transition: opened}
	}
	n := 0
	for otlpRecordSize(epoch, 1, "event", event(n)) < recordByteMax {
		n++
	}
	if got := otlpRecordSize(epoch, 1, "event", event(n)); got != recordByteMax {
		t.Fatalf("no entry length gives a record of exactly %d bytes (%d at %d)", recordByteMax, got, n)
	}
	if _, err := (&fakeSink{}).Send(context.Background(), snap, []transition{event(n)}); err != nil {
		t.Fatalf("a record of exactly %d bytes: %v", recordByteMax, err)
	}
	if _, err := (&fakeSink{}).Send(context.Background(), snap, []transition{event(n + 1)}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("400 event record of %d bytes", recordByteMax+1)) {
		t.Fatalf("a record of %d bytes: %v", recordByteMax+1, err)
	}
}

func TestAnEventOfAnyEntryIdFitsOneRecord(t *testing.T) {
	full := 0
	for otlpRecordSize(strings.Repeat("e", 32), 1, "event", transition{Epoch: strings.Repeat("e", 32), Seq: 1, Tick: 1, Key: "work/" + strings.Repeat("x", full) + "/malformed_claim", Queue: "work", Entry: strings.Repeat("x", full), Condition: "malformed_claim", Transition: opened}) < recordByteMax {
		full++
	}
	for _, row := range []struct {
		name  string
		entry string
		whole bool
	}{
		{name: "a short id goes whole", entry: "amber", whole: true},
		{name: "a 300-character id is cut, with the digest of its whole key", entry: strings.Repeat("y", 300)},
		{name: "an id whose whole record would just reach 1024 B is cut", entry: strings.Repeat("x", full)},
		{name: "an id of 300 quotes, each escaped twice, is cut", entry: strings.Repeat(`"`, 300)},
		{name: "an id of 300 control characters is cut", entry: strings.Repeat("\x01", 300)},
		{name: "an id of 4000 multibyte runes is cut on a rune boundary", entry: strings.Repeat("é", 4000)},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			box := outbox{dir: filepath.Join(dir, "outbox")}
			now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
			key := "work/" + row.entry + "/malformed_claim"
			move := transition{Key: key, Queue: "work", Entry: row.entry, Condition: "malformed_claim"}
			opens, resolves := move, move
			opens.Transition, resolves.Transition = opened, resolved
			if _, err := box.append([]transition{opens}, 1, now); err != nil {
				t.Fatal(err)
			}
			if _, err := box.append([]transition{resolves}, 2, now.Add(5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			head, err := box.head()
			if err != nil {
				t.Fatal(err)
			}
			st := status{Schema: statusSchema, Host: "merlin", CompletedAt: now, Seq: 2, Epoch: head.Epoch, EventsThrough: head.Seq, Sources: map[string]string{"manifest": "ok"}}
			if err := writeJSONAtomic(filepath.Join(dir, "status.json"), st); err != nil {
				t.Fatal(err)
			}
			snk := &fakeSink{}
			post := courier{box: box, status: filepath.Join(dir, "status.json"), state: filepath.Join(dir, "deliver"), sink: snk}
			if err := post.flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got, _ := post.acked(head.Epoch); got.Seq != 2 || len(snk.sent) != 2 {
				t.Fatalf("acked %d with %d events sent, want both", got.Seq, len(snk.sent))
			}
			sum := sha256.Sum256([]byte(key))
			for _, e := range snk.sent {
				if n := otlpRecordSize(e.Epoch, e.Seq, "event", e); n > recordByteMax {
					t.Fatalf("event record of %d bytes", n)
				}
				switch {
				case row.whole && (e.Truncated || e.KeySHA256 != "" || e.Key != key || e.Entry != row.entry):
					t.Fatalf("a short event was changed: %+v", e)
				case !row.whole && (!e.Truncated || e.KeySHA256 != hex.EncodeToString(sum[:]) || !utf8.ValidString(e.Entry) || !strings.HasPrefix(row.entry, e.Entry) || e.Key != e.Queue+"/"+e.Entry+"/"+e.Condition || e.Condition != "malformed_claim"):
					t.Fatalf("a long event is not cut with its digest: %+v", e)
				}
			}
			if a, b := snk.sent[0], snk.sent[1]; a.Key != b.Key || a.KeySHA256 != b.KeySHA256 || a.Transition != opened || b.Transition != resolved {
				t.Fatalf("open and resolve no longer pair: %+v %+v", a, b)
			}
		})
	}
}
