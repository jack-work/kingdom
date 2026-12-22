package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	receiverTenant   = "gluck"
	receiverRowExtra = 64
	receiverMaxRec   = 2000
	receiverMaxLen   = 1024
	receiverMaxRows  = 200_000   // clock.go:131
	receiverWireMax  = 4 << 20   // ingest.go:46
	receiverWireHour = 64 << 20  // ingest.go:48
	receiverBodyHour = 256 << 20 // ingest.go:48
)

// Every rule of this model cites figscope at 7835fd4, so a model kinder than
// the receiver cannot pass a row the receiver would refuse.

type rcvKey struct{ stream, epoch string }

type rcvEvent struct {
	id   string
	size int64
}

type rcvCursor struct{ applied, maxSeen int64 }

type rcvLatest struct{ ns, seq, size int64 }

type rcvRecord struct {
	kind string
	seq  int64
	id   string
	tns  int64
	body string
}

type rcvRequest struct {
	stream, epoch string
	events        []rcvRecord
	snapshot      *rcvRecord
}

type rcvState struct {
	events      map[rcvKey]map[int64]rcvEvent
	cursor      map[rcvKey]rcvCursor
	latest      map[rcvKey]rcvLatest
	bytes, rows int64
}

func (s rcvState) clone() rcvState {
	out := rcvState{events: map[rcvKey]map[int64]rcvEvent{}, cursor: maps.Clone(s.cursor), latest: maps.Clone(s.latest), bytes: s.bytes, rows: s.rows}
	for k, m := range s.events {
		out.events[k] = maps.Clone(m)
	}
	return out
}

type receiverModel struct {
	mu         sync.Mutex
	logical    int64
	requestMax int64
	maxRows    int64
	st         rcvState
}

func newReceiverModel(logical, requestMax int64) *receiverModel {
	return &receiverModel{logical: logical, requestMax: requestMax, maxRows: receiverMaxRows, st: rcvState{events: map[rcvKey]map[int64]rcvEvent{}, cursor: map[rcvKey]rcvCursor{}, latest: map[rcvKey]rcvLatest{}}}
}

func rcvRowBytes(stream, epoch, id, body string) int64 {
	return int64(len(receiverTenant) + len(stream) + len(epoch) + len(id) + len(body) + receiverRowExtra)
}

func rcvMeasure(r rcvRecord, stream, epoch string) string {
	attrs := map[string]any{"clock.stream": stream, "clock.epoch": epoch, "clock.seq": r.seq, "clock.kind": r.kind}
	if r.kind == "event" {
		attrs["clock.event_id"] = r.id
	}
	raw, _ := json.Marshal(map[string]any{"body": r.body, "attrs": attrs, "t_ns": r.tns})
	return string(raw)
}

type rcvAnswer struct {
	status int
	retry  int
	ack    string
	msg    string
}

func (m *receiverModel) apply(req rcvRequest, failCommit bool) rcvAnswer {
	m.mu.Lock()
	defer m.mu.Unlock()
	var want int64
	for _, e := range req.events {
		want += rcvRowBytes(req.stream, req.epoch, e.id, rcvMeasure(e, req.stream, req.epoch))
	}
	if req.snapshot != nil {
		want += rcvRowBytes(req.stream, req.epoch, "", rcvMeasure(*req.snapshot, req.stream, req.epoch))
	}
	if want > m.requestMax { // clock.go:316
		return rcvAnswer{status: http.StatusRequestEntityTooLarge, msg: "too large"}
	}
	saved := m.st.clone()
	ans := m.applyTx(req, failCommit)
	if ans.status != http.StatusOK {
		m.st = saved
	}
	return ans
}

func (m *receiverModel) applyTx(req rcvRequest, failCommit bool) rcvAnswer {
	st := &m.st
	k := rcvKey{req.stream, req.epoch}
	fits := func(size int64) bool { return st.bytes+size <= m.logical && st.rows+1 <= m.maxRows } // clock.go:350
	cur, ok := st.cursor[k]
	if !ok {
		size := rcvRowBytes(req.stream, req.epoch, "", "")
		if !fits(size) {
			return rcvAnswer{status: http.StatusServiceUnavailable, retry: 60, msg: "clock store full"}
		}
		st.cursor[k] = cur
		st.bytes, st.rows = st.bytes+size, st.rows+1
	}
	if st.events[k] == nil {
		st.events[k] = map[int64]rcvEvent{}
	}
	stored, refused := 0, 0
	for _, e := range req.events {
		if have, ok := st.events[k][e.seq]; ok {
			if have.id != e.id {
				return rcvAnswer{status: http.StatusConflict, msg: fmt.Sprintf("clock seq %d reused with another event", e.seq)}
			}
			continue
		}
		if e.seq <= cur.applied {
			continue
		}
		size := rcvRowBytes(req.stream, req.epoch, e.id, rcvMeasure(e, req.stream, req.epoch))
		contiguous := e.seq == cur.applied+1
		for contiguous && !fits(size) {
			top := int64(-1)
			for q := range st.events[k] {
				if q > cur.applied+1 && q > top {
					top = q
				}
			}
			if top < 0 {
				break
			}
			st.bytes, st.rows = st.bytes-st.events[k][top].size, st.rows-1
			delete(st.events[k], top)
		}
		if !fits(size) {
			refused++
			continue
		}
		st.events[k][e.seq] = rcvEvent{id: e.id, size: size}
		st.bytes, st.rows = st.bytes+size, st.rows+1
		cur.maxSeen = max(cur.maxSeen, e.seq)
		stored++
		if contiguous {
			for {
				if _, ok := st.events[k][cur.applied+1]; !ok {
					break
				}
				cur.applied++
			}
		}
	}
	if s := req.snapshot; s != nil {
		prev, had := st.latest[k]
		if !had || s.tns > prev.ns {
			size := rcvRowBytes(req.stream, req.epoch, "", rcvMeasure(*s, req.stream, req.epoch))
			delta, drow := size, int64(1)
			if had {
				delta, drow = size-prev.size, 0
			}
			if st.bytes+delta > m.logical || st.rows+drow > m.maxRows { // clock.go:425
				refused++
			} else {
				st.latest[k] = rcvLatest{ns: s.tns, seq: s.seq, size: size}
				st.bytes, st.rows = st.bytes+delta, st.rows+drow
				stored++
			}
		}
	}
	if refused > 0 && stored == 0 {
		return rcvAnswer{status: http.StatusServiceUnavailable, retry: 60, msg: "clock store full"}
	}
	st.cursor[k] = cur
	if failCommit {
		return rcvAnswer{status: http.StatusServiceUnavailable, retry: 5, msg: "clock commit failed"}
	}
	return rcvAnswer{status: http.StatusOK, ack: req.epoch + " " + strconv.FormatInt(cur.applied, 10)}
}

func (m *receiverModel) prune(stream, epoch string, consumed int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := rcvKey{stream, epoch}
	upTo := min(consumed, m.st.cursor[k].applied)
	var n int64
	for q, e := range m.st.events[k] {
		if q <= upTo {
			delete(m.st.events[k], q)
			m.st.bytes, m.st.rows = m.st.bytes-e.size, m.st.rows-1
			n++
		}
	}
	return n
}

func (m *receiverModel) restore(stream, epoch string, applied int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := rcvKey{stream, epoch}
	for q, e := range m.st.events[k] {
		if q > applied {
			delete(m.st.events[k], q)
			m.st.bytes, m.st.rows = m.st.bytes-e.size, m.st.rows-1
		}
	}
	m.st.cursor[k] = rcvCursor{applied: applied, maxSeen: applied}
}

type rcvConsumed struct{ tenant, stream, epoch string }

// clock.go:504-553: a line that is not exactly four fields with a seq, or a
// second line for the same key, voids that key; a missing file voids all.
func readConsumed(text string) map[rcvConsumed]int64 {
	out, bad := map[rcvConsumed]int64{}, map[rcvConsumed]bool{}
	for line := range strings.Lines(text) {
		fs := strings.Fields(line)
		if len(fs) < 3 {
			continue
		}
		key := rcvConsumed{fs[0], fs[1], fs[2]}
		_, dup := out[key]
		if dup || len(fs) != 4 {
			bad[key] = true
			continue
		}
		seq, err := strconv.ParseInt(fs[3], 10, 64)
		if err != nil || seq < 0 {
			bad[key] = true
			continue
		}
		out[key] = seq
	}
	for key := range bad {
		delete(out, key)
	}
	return out
}

func (m *receiverModel) stored(stream, epoch string) []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.st.events[rcvKey{stream, epoch}]))
}

func (m *receiverModel) cursorOf(stream, epoch string) rcvCursor {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st.cursor[rcvKey{stream, epoch}]
}

type otlpWire struct {
	ResourceLogs []struct {
		ScopeLogs []struct {
			LogRecords []struct {
				TimeUnixNano string `json:"timeUnixNano"`
				Body         struct {
					StringValue *string `json:"stringValue"`
				} `json:"body"`
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue *string `json:"stringValue"`
						IntValue    *string `json:"intValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
}

func parseClockWire(raw []byte) (rcvRequest, string) {
	var w otlpWire
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if err := dec.Decode(&w); err != nil {
		return rcvRequest{}, "decode failed"
	}
	var req rcvRequest
	n := 0
	for _, rl := range w.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, lr := range sl.LogRecords {
				if n++; n > receiverMaxRec {
					return rcvRequest{}, "too many clock records"
				}
				strs, ints := map[string]string{}, map[string]int64{}
				for _, a := range lr.Attributes {
					switch {
					case a.Value.StringValue != nil:
						strs[a.Key] = *a.Value.StringValue
					case a.Value.IntValue != nil:
						v, err := strconv.ParseInt(*a.Value.IntValue, 10, 64)
						if err != nil {
							return rcvRequest{}, "bad int"
						}
						ints[a.Key] = v
					}
				}
				stream, epoch, kind := strs["clock.stream"], strs["clock.epoch"], strs["clock.kind"]
				for _, s := range []string{stream, epoch, kind} {
					if s == "" || len(s) > 64 || strings.ContainsAny(s, " \t\r\n") {
						return rcvRequest{}, "clock.stream, clock.epoch and clock.kind needed"
					}
				}
				if req.stream == "" && req.epoch == "" {
					req.stream, req.epoch = stream, epoch
				} else if stream != req.stream || epoch != req.epoch {
					return rcvRequest{}, "one clock stream and epoch per request"
				}
				seq, ok := ints["clock.seq"]
				if !ok {
					return rcvRequest{}, "clock.seq must be an integer"
				}
				tns, _ := strconv.ParseInt(lr.TimeUnixNano, 10, 64)
				body := ""
				if lr.Body.StringValue != nil {
					body = *lr.Body.StringValue
				}
				rec := rcvRecord{kind: kind, seq: seq, tns: tns, body: body}
				switch kind {
				case "event":
					id := strs["clock.event_id"]
					if id == "" || len(id) > 64 || seq < 1 {
						return rcvRequest{}, "event needs clock.event_id and seq >= 1"
					}
					rec.id = id
				case "snapshot":
					if req.snapshot != nil || tns <= 0 || seq < 0 {
						return rcvRequest{}, "one snapshot with a timestamp"
					}
				default:
					return rcvRequest{}, "bad clock.kind"
				}
				if len(rcvMeasure(rec, stream, epoch)) > receiverMaxLen {
					return rcvRequest{}, "record too long"
				}
				if kind == "snapshot" {
					req.snapshot = &rec
				} else {
					req.events = append(req.events, rec)
				}
			}
		}
	}
	if n == 0 {
		return rcvRequest{}, "no records"
	}
	slices.SortStableFunc(req.events, func(a, b rcvRecord) int { return int(a.seq - b.seq) })
	return req, ""
}

type figscopeCase struct {
	Name    string `json:"name"`
	Logical int64  `json:"logical"`
	Steps   []struct {
		Do       string            `json:"do"`
		Listener string            `json:"listener"`
		Path     string            `json:"path"`
		Header   *string           `json:"header"`
		Twice    bool              `json:"twice"`
		Stream   string            `json:"stream"`
		Epoch    string            `json:"epoch"`
		Events   []json.RawMessage `json:"events"`
		Range    []int64           `json:"range"`
		Pad      int               `json:"pad"`
		Snapshot *struct {
			T   int64 `json:"t"`
			Seq int64 `json:"seq"`
		} `json:"snapshot"`
		Bad        string  `json:"bad"`
		Next       bool    `json:"next"`
		FailCommit bool    `json:"fail_commit"`
		Consumed   *string `json:"consumed"`
		Fill       *struct {
			From int64 `json:"from"`
			Pad  int   `json:"pad"`
		} `json:"fill"`
		Expect struct {
			Status   int     `json:"status"`
			Ack      *string `json:"ack"`
			Stored   []int64 `json:"stored"`
			Applied  *int64  `json:"applied"`
			MaxSeen  *int64  `json:"max_seen"`
			Latest   *int64  `json:"latest_seq"`
			Pruned   *int64  `json:"pruned"`
			Empty    bool    `json:"clock_empty"`
			StoredIn *struct {
				Stream string  `json:"stream"`
				Epoch  string  `json:"epoch"`
				Seqs   []int64 `json:"seqs"`
			} `json:"stored_in"`
		} `json:"expect"`
	} `json:"steps"`
}

var figscopeServerOnly = []string{"C12 ", "C13 ", "C15 ", "O1 ", "F1 ", "F2 ", "B3 "}

func expandSeqs(spec []int64) []int64 {
	out := []int64{}
	for i := 0; i < len(spec); i++ {
		if spec[i] < 0 {
			for q := out[len(out)-1] + 1; q <= -spec[i]; q++ {
				out = append(out, q)
			}
			continue
		}
		out = append(out, spec[i])
	}
	slices.Sort(out)
	return out
}

func TestTheReceiverModelAnswersFigscopesOwnClockRows(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "figscope-clock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []figscopeCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, c := range f.Cases {
		if slices.ContainsFunc(figscopeServerOnly, func(p string) bool { return strings.HasPrefix(c.Name, p) }) {
			continue
		}
		ran++
		t.Run(c.Name, func(t *testing.T) {
			m := newReceiverModel(cmp.Or(c.Logical, (8<<20)/4), (8<<20)/16)
			for i, s := range c.Steps {
				stream, epoch := cmp.Or(s.Stream, "merlin"), cmp.Or(s.Epoch, "E")
				where := fmt.Sprintf("step %d", i)
				build := func(seqs []int64, ids map[int64]string, pad int) (rcvRequest, string) {
					req := rcvRequest{stream: stream, epoch: epoch}
					n := len(seqs)
					if s.Snapshot != nil {
						n++
					}
					if n > receiverMaxRec {
						return req, "too many"
					}
					for j, q := range seqs {
						id := ids[q]
						if id == "" {
							id = "c0ffee-" + strconv.FormatInt(q, 10)
						}
						rec := rcvRecord{kind: "event", seq: q, id: id, body: "clock event " + strconv.FormatInt(q, 10) + strings.Repeat("x", pad)}
						if s.Bad == "no-seq" || s.Bad == "two-streams" && j == len(seqs)-1 {
							return req, "bad"
						}
						if len(rcvMeasure(rec, stream, epoch)) > receiverMaxLen {
							return req, "long"
						}
						req.events = append(req.events, rec)
					}
					slices.SortStableFunc(req.events, func(a, b rcvRecord) int { return int(a.seq - b.seq) })
					if sn := s.Snapshot; sn != nil {
						req.snapshot = &rcvRecord{kind: "snapshot", seq: sn.Seq, tns: sn.T, body: "clock snapshot " + strconv.FormatInt(sn.Seq, 10) + strings.Repeat("x", pad)}
					}
					return req, ""
				}
				send := func() rcvAnswer {
					var seqs []int64
					if len(s.Range) == 2 {
						for q := s.Range[0]; q <= s.Range[1]; q++ {
							seqs = append(seqs, q)
						}
					}
					if s.Next {
						seqs = append(seqs, m.cursorOf(stream, epoch).applied+1)
					}
					ids := map[int64]string{}
					for _, r := range s.Events {
						var q int64
						if json.Unmarshal(r, &q) == nil {
							seqs = append(seqs, q)
							continue
						}
						var pair []any
						if err := json.Unmarshal(r, &pair); err != nil || len(pair) != 2 {
							t.Fatalf("%s: bad event %s", where, r)
						}
						q = int64(pair[0].(float64))
						ids[q] = pair[1].(string)
						seqs = append(seqs, q)
					}
					req, bad := build(seqs, ids, s.Pad)
					if bad != "" {
						return rcvAnswer{status: http.StatusBadRequest}
					}
					return m.apply(req, s.FailCommit)
				}
				switch s.Do {
				case "reopen":
					continue
				case "lose-reply":
					if a := send(); a.status != http.StatusOK {
						t.Fatalf("%s: the commit whose reply is lost answered %d", where, a.status)
					}
					continue
				case "fill":
					for q := s.Fill.From; ; q++ {
						req, _ := build([]int64{q}, nil, s.Fill.Pad)
						if a := m.apply(req, false); a.status != http.StatusOK || !slices.Contains(m.stored(stream, epoch), q) {
							break
						}
					}
				case "consumed":
					text := ""
					if s.Consumed != nil {
						text = *s.Consumed
					}
					var n int64
					for k, q := range readConsumed(text) {
						if k.tenant == receiverTenant {
							n += m.prune(k.stream, k.epoch, q)
						}
					}
					if e := s.Expect.Pruned; e != nil && n != *e {
						t.Fatalf("%s: pruned %d, want %d", where, n, *e)
					}
				default:
					a := send()
					if e := s.Expect.Status; e != 0 && a.status != e {
						t.Fatalf("%s: status %d, want %d (%s)", where, a.status, e, a.msg)
					}
					if e := s.Expect.Ack; e != nil && a.ack != *e {
						t.Fatalf("%s: ack %q, want %q", where, a.ack, *e)
					}
				}
				e := s.Expect
				if e.Stored != nil {
					if got := m.stored(stream, epoch); !slices.Equal(got, expandSeqs(e.Stored)) && !(len(got) == 0 && len(expandSeqs(e.Stored)) == 0) {
						t.Fatalf("%s: stored %v, want %v", where, got, expandSeqs(e.Stored))
					}
				}
				if in := e.StoredIn; in != nil {
					if got := m.stored(in.Stream, in.Epoch); span(got) != span(expandSeqs(in.Seqs)) {
						t.Fatalf("%s: %s stores %v, want %v", where, in.Stream, got, in.Seqs)
					}
				}
				cur := m.cursorOf(stream, epoch)
				if e.Applied != nil && cur.applied != *e.Applied || e.MaxSeen != nil && cur.maxSeen != *e.MaxSeen {
					t.Fatalf("%s: cursor %+v, want applied %v max_seen %v", where, cur, e.Applied, e.MaxSeen)
				}
				if e.Latest != nil && m.st.latest[rcvKey{stream, epoch}].seq != *e.Latest {
					t.Fatalf("%s: latest seq %d, want %d", where, m.st.latest[rcvKey{stream, epoch}].seq, *e.Latest)
				}
				if e.Empty && (m.st.rows != 0) {
					t.Fatalf("%s: the model holds %d rows, want none", where, m.st.rows)
				}
			}
		})
	}
	if ran != 23 {
		t.Fatalf("%d of figscope's rows ran against the model, want 23", ran)
	}
}

type rcvBucket struct {
	capacity, perSecond, level float64
	last                       time.Time
}

func hourly(perHour int64) *rcvBucket {
	return &rcvBucket{capacity: float64(perHour), perSecond: float64(perHour) / 3600, level: float64(perHour)}
}

// ingest.go:183-191
func (b *rcvBucket) take(now time.Time, n float64) (time.Duration, bool) {
	if !b.last.IsZero() {
		b.level = min(b.capacity, b.level+now.Sub(b.last).Seconds()*b.perSecond)
	}
	b.last = now
	if b.level < n {
		return time.Duration((n - b.level) / b.perSecond * float64(time.Second)), false
	}
	b.level -= n
	return 0, true
}

type receiverFaults struct {
	down, loseReply, failCommit bool
	unknownClient, clockOff     bool
	busy, logHeld               bool
	page                        string
	drop                        []int64
	ackEpoch                    string
	ackAbove                    bool
	ackHeaders                  *int
	status                      int
	retryAfter                  string
}

type seenRequest struct {
	header http.Header
	path   string
	method string
	events []int64
	snap   bool
	last   bool
	raw    []byte
}

type receiver struct {
	model   *receiverModel
	token   string
	wireMax int
	request *rcvBucket
	wire    *rcvBucket
	body    *rcvBucket
	mu      sync.Mutex
	faults  receiverFaults
	seen    []seenRequest
	now     time.Time
	quiet   time.Time
	early   int
}

func newReceiver(model *receiverModel, token string, wireMax int, wirePerHour int64) *receiver {
	return &receiver{
		model: model, token: token, wireMax: wireMax,
		request: &rcvBucket{capacity: 20, perSecond: 2, level: 20}, // ingest.go:48
		wire:    hourly(wirePerHour),
		body:    hourly(receiverBodyHour),
	}
}

func (rc *receiver) refuse(w http.ResponseWriter, status int, msg string, retry time.Duration) {
	if retry > 0 {
		rc.askToWait(w, strconv.Itoa(int(retry/time.Second)+1)) // ingest.go:231
	}
	http.Error(w, msg, status)
}

func (rc *receiver) askToWait(w http.ResponseWriter, value string) {
	w.Header().Set("Retry-After", value)
	if n, err := strconv.Atoi(value); err == nil {
		rc.quiet = rc.now.Add(time.Duration(n) * time.Second)
	}
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.now.Before(rc.quiet) {
		rc.early++
	}
	f := rc.faults
	if f.down {
		hangUp(w)
		return
	}
	req, bad := parseClockWire(raw)
	got := seenRequest{header: r.Header.Clone(), path: r.URL.Path, method: r.Method, raw: raw, snap: req.snapshot != nil, last: r.Close}
	for _, e := range req.events {
		got.events = append(got.events, e.seq)
	}
	rc.seen = append(rc.seen, got)
	if r.Method != http.MethodPost || r.URL.Path != "/v1/logs" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+rc.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if f.unknownClient { // ingest.go:78-81
		rc.refuse(w, http.StatusForbidden, "client is not an ingest tenant", 0)
		return
	}
	if wait, ok := rc.request.take(rc.now, 1); !ok { // ingest.go:65
		rc.refuse(w, http.StatusTooManyRequests, "ingest rate exceeded", wait)
		return
	}
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(ct) != "application/json" { // otlp.go:403-407
		rc.refuse(w, http.StatusUnsupportedMediaType, "content type must be application/x-protobuf or application/json", 0)
		return
	}
	if len(raw) > rc.wireMax { // otlp.go:418
		rc.refuse(w, http.StatusRequestEntityTooLarge, "body too large", 0)
		return
	}
	if wait, ok := rc.wire.take(rc.now, float64(len(raw))); !ok { // otlp.go:422
		rc.refuse(w, http.StatusTooManyRequests, "ingest rate exceeded", wait)
		return
	}
	if v := r.Header.Values(clockHeader); len(v) != 1 || v[0] != "v1" { // clock.go:191-202
		rc.refuse(w, http.StatusBadRequest, "Figscope-Clock must be v1", 0)
		return
	}
	if f.clockOff { // clock.go:211-213
		rc.refuse(w, http.StatusForbidden, "clock disabled", 0)
		return
	}
	if bad != "" {
		rc.refuse(w, http.StatusBadRequest, bad, 0)
		return
	}
	auth := r.Header.Get("Authorization")
	switch f.page {
	case "body":
		http.Error(w, "edge error, your request had Authorization: "+auth+" and "+rc.token, http.StatusBadGateway)
		return
	case "edge 409":
		http.Error(w, "<html><title>DNS resolution error | "+r.Host+"</title> Error 1001 clock seq 2 reused with another event", http.StatusConflict)
		return
	case "json 409":
		http.Error(w, `{"error":"clock seq 2 reused with another event"}`, http.StatusConflict)
		return
	case "long body":
		http.Error(w, strings.Repeat("x", 190)+rc.token, http.StatusBadGateway)
		return
	case "cut in the token", "words after the reply":
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			head, body := "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 500\r\n\r\n", "your token was "+rc.token[:len(tokenPart)+2]
			if f.page == "words after the reply" {
				head, body = "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 5\r\n\r\n", "error"+rc.token
			}
			io.WriteString(conn, head+body)
			conn.Close()
		}
		return
	case "not http":
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			io.WriteString(conn, rc.token+"\r\n\r\n")
			conn.Close()
		}
		return
	case "ack":
		w.Header().Set(clockAckHeader, auth+" 1")
		return
	case "ack epoch":
		w.Header().Set(clockAckHeader, rc.token+" 1")
		return
	}
	if f.status != 0 {
		if f.retryAfter != "" {
			rc.askToWait(w, f.retryAfter)
		}
		http.Error(w, "refused by the fixture", f.status)
		return
	}
	if wait, ok := rc.body.take(rc.now, float64(len(raw))); !ok { // otlp.go:373
		rc.refuse(w, http.StatusTooManyRequests, "ingest rate exceeded", wait)
		return
	}
	if f.busy { // clock.go:307
		rc.refuse(w, http.StatusServiceUnavailable, "clock busy", 2*time.Second)
		return
	}
	if f.logHeld { // clock.go:184
		rc.refuse(w, http.StatusServiceUnavailable, "clock log held by a reader", 5*time.Second)
		return
	}
	req.events = slices.DeleteFunc(req.events, func(e rcvRecord) bool { return slices.Contains(f.drop, e.seq) })
	a := rc.model.apply(req, f.failCommit)
	if f.loseReply {
		hangUp(w)
		return
	}
	if a.status != http.StatusOK {
		rc.refuse(w, a.status, a.msg, time.Duration(a.retry)*time.Second)
		return
	}
	ack := a.ack
	if f.ackEpoch != "" {
		_, seq, _ := strings.Cut(ack, " ")
		ack = f.ackEpoch + " " + seq
	}
	if f.ackAbove && len(req.events) > 0 {
		ack = req.epoch + " " + strconv.FormatInt(req.events[len(req.events)-1].seq+1, 10)
	}
	n := 1
	if f.ackHeaders != nil {
		n = *f.ackHeaders
	}
	for range n {
		w.Header().Add(clockAckHeader, ack)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte("{}"))
}

func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}
