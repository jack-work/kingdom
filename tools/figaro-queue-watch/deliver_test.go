package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func seedOutbox(t *testing.T, dir string, moves []transition) (outbox, position) {
	t.Helper()
	box := outbox{dir: filepath.Join(dir, "outbox")}
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	if _, err := box.append(moves, 1, now); err != nil {
		t.Fatal(err)
	}
	head, err := box.head()
	if err != nil {
		t.Fatal(err)
	}
	st := status{Schema: statusSchema, Host: "merlin", CompletedAt: now, Seq: 1, Epoch: head.Epoch, EventsThrough: head.Seq}
	if err := writeJSONAtomic(filepath.Join(dir, "status.json"), st); err != nil {
		t.Fatal(err)
	}
	return box, head
}

func flips(keys ...string) []transition {
	var out []transition
	for _, k := range keys {
		kind := opened
		if strings.HasPrefix(k, "-") {
			kind, k = resolved, k[1:]
		}
		out = append(out, transition{Key: "work/" + k + "/malformed_claim", Queue: "work", Entry: k, Condition: "malformed_claim", Transition: kind})
	}
	return out
}

func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, _ := os.ReadFile(path)
		out[strings.TrimPrefix(path, root)] = string(raw)
		return nil
	})
	return out
}

func TestTheClockPrunesOnlyThroughTheAgentsAckForItsEpoch(t *testing.T) {
	dir := t.TempDir()
	box := outbox{dir: filepath.Join(dir, "outbox")}
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	for _, m := range [][]transition{flips("a"), flips("-a"), flips("b"), flips("-b"), flips("c")} {
		if _, err := box.append(m, 1, now); err != nil {
			t.Fatal(err)
		}
	}
	head, _ := box.head()
	deliver := filepath.Join(t.TempDir(), "deliver")
	var logs strings.Builder
	c := &clock{dir: dir, delivery: deliver, log: log.New(&logs, "", 0)}
	for _, row := range []struct {
		name   string
		record *delivery
		block  bool
		kept   []int64
		pruned int64
		bad    bool
	}{
		{name: "a record that cannot be read: a fault, nothing pruned", block: true, kept: []int64{1, 2, 3, 4, 5}, bad: true},
		{name: "no delivery record: nothing pruned", kept: []int64{1, 2, 3, 4, 5}},
		{name: "another epoch's record: nothing pruned", record: &delivery{Epoch: "0ther", Acked: 5}, kept: []int64{1, 2, 3, 4, 5}},
		{name: "ack 3: 1 to 3 pruned, the mark written", record: &delivery{Epoch: head.Epoch, Acked: 3}, kept: []int64{4, 5}, pruned: 3},
		{name: "ack past the head: refused, nothing more pruned", record: &delivery{Epoch: head.Epoch, Acked: 9}, kept: []int64{4, 5}, pruned: 3, bad: true},
		{name: "ack below the mark: nothing changes", record: &delivery{Epoch: head.Epoch, Acked: 2}, kept: []int64{4, 5}, pruned: 3},
		{name: "ack 5: the still-open 5 stays pinned", record: &delivery{Epoch: head.Epoch, Acked: 5}, kept: []int64{5}, pruned: 5},
	} {
		os.Remove(filepath.Join(deliveryPath(deliver), "in-the-way"))
		os.Remove(deliveryPath(deliver))
		if row.block {
			if err := os.MkdirAll(filepath.Join(deliveryPath(deliver), "in-the-way"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if row.record != nil {
			if err := writeJSONAtomic(deliveryPath(deliver), row.record); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.takeAck(box, head.Epoch); (err != nil) != row.bad {
			t.Fatalf("%s: fault %v, want %v; log %q", row.name, err, row.bad, logs.String())
		}
		if got, _ := box.seqs(); !slices.Equal(got, row.kept) {
			t.Fatalf("%s: outbox keeps %v, want %v", row.name, got, row.kept)
		}
		if got, _ := box.prunedThrough(head.Epoch); got != row.pruned {
			t.Fatalf("%s: pruned mark %d, want %d", row.name, got, row.pruned)
		}
	}
	if h, _ := box.head(); h.Seq != 5 {
		t.Fatalf("head %d after pruning, want 5: a seq must never be reused", h.Seq)
	}
}

func TestTheMarkIsOnDiskBeforeTheFirstDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes from a read-only directory")
	}
	box, head := seedOutbox(t, t.TempDir(), flips("a", "-a", "b", "-b"))
	if err := os.Chmod(box.eventsDir(), 0o500); err != nil {
		t.Fatal(err)
	}
	err := box.prune(position{Epoch: head.Epoch, Seq: 4})
	os.Chmod(box.eventsDir(), 0o700)
	if err == nil {
		t.Fatal("the delete did not fail, so this row shows nothing")
	}
	// A crash here must leave the mark: with the files gone and no mark, seq 1
	// would be used again in the same epoch.
	if err := os.RemoveAll(box.eventsDir()); err != nil {
		t.Fatal(err)
	}
	if h, err := box.head(); err != nil || h.Seq != 4 || h.Epoch != head.Epoch {
		t.Fatalf("head %+v %v after a prune cut short, want seq 4 of the same epoch", h, err)
	}
}

func TestTheCourierWritesOnlyItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	box, head := seedOutbox(t, dir, flips("a", "-a", "b"))
	before := treeOf(t, dir)
	deliver := filepath.Join(t.TempDir(), "deliver")
	post := courier{box: box, status: filepath.Join(dir, "status.json"), state: deliver, sink: &fakeSink{}}
	if err := post.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := treeOf(t, dir); !maps.Equal(before, after) {
		t.Fatalf("the courier changed the clock's directory: %v -> %v", before, after)
	}
	if got := treeOf(t, deliver); len(got) != 1 || got["/delivery.json"] == "" {
		t.Fatalf("the courier wrote %v, want delivery.json alone", got)
	}
	if got, _ := post.acked(head.Epoch); got.Seq != 3 {
		t.Fatalf("acked %d, want 3", got.Seq)
	}
}

func TestAnEventThatGoesBetweenTheListAndTheRead(t *testing.T) {
	gone := func(t *testing.T, box outbox, seq int64) {
		if err := os.Remove(box.eventPath(seq)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nowhere", box.eventPath(seq)); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name  string
		acked int64
		race  func(*testing.T, outbox, string)
		sent  []int64
		hole  bool
	}{
		{name: "at or below the ack it is not needed", acked: 2, sent: []int64{3},
			race: func(t *testing.T, box outbox, _ string) { gone(t, box, 1) }},
		{name: "a prune between the two moves the mark: listed again and the rest is sent", sent: []int64{3},
			race: func(t *testing.T, box outbox, epoch string) {
				first, err := os.ReadFile(box.eventPath(1))
				if err != nil {
					t.Fatal(err)
				}
				os.Remove(box.eventPath(1))
				if err := syscall.Mkfifo(box.eventPath(1), 0o600); err != nil {
					t.Fatal(err)
				}
				go func() {
					w, err := os.OpenFile(box.eventPath(1), os.O_WRONLY, 0)
					if err != nil {
						return
					}
					defer w.Close()
					writeJSONAtomic(box.prunedPath(), position{Epoch: epoch, Seq: 2})
					os.Remove(box.eventPath(2))
					w.Write(first)
				}()
			}},
		{name: "above the mark it is a hole and nothing is sent", hole: true,
			race: func(t *testing.T, box outbox, _ string) { gone(t, box, 2) }},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir, deliver := t.TempDir(), filepath.Join(t.TempDir(), "deliver")
			box, head := seedOutbox(t, dir, flips("a", "-a", "b"))
			if row.acked > 0 {
				if err := writeJSONAtomic(deliveryPath(deliver), delivery{Epoch: head.Epoch, Acked: row.acked, Sent: 3}); err != nil {
					t.Fatal(err)
				}
			}
			snk := &fakeSink{stored: map[string]map[int64]string{head.Epoch: {1: "x", 2: "x"}}, applied: map[string]int64{head.Epoch: 2}}
			row.race(t, box, head.Epoch)
			err := courier{box: box, status: filepath.Join(dir, "status.json"), state: deliver, sink: snk}.flush(context.Background())
			if row.hole != (err != nil) || row.hole && (!strings.Contains(err.Error(), "refusing to send a hole") || snk.calls != 0) {
				t.Fatalf("flush %v after %d sends, hole wanted %v", err, snk.calls, row.hole)
			}
			var sent []int64
			for _, e := range snk.sent {
				sent = append(sent, e.Seq)
			}
			if !slices.Equal(sent, row.sent) {
				t.Fatalf("sent %v, want %v", sent, row.sent)
			}
		})
	}
}

func TestNothingIsSentWhenTheRecordCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir, deliver := t.TempDir(), t.TempDir()
	box, _ := seedOutbox(t, dir, flips("a"))
	if err := os.Chmod(deliver, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(deliver, 0o700)
	snk := &fakeSink{}
	err := courier{box: box, status: filepath.Join(dir, "status.json"), state: deliver, sink: snk}.flush(context.Background())
	if err == nil || snk.calls != 0 {
		t.Fatalf("flush %v after %d sends: a Retry-After in the reply would have been lost", err, snk.calls)
	}
}

func TestAFailureRecordsABoundedWaitAndError(t *testing.T) {
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		name     string
		err      error
		before   int
		wait     time.Duration
		conflict bool
	}{
		{name: "a Retry-After below the first wait does not shorten it", err: &refusal{status: 429, retry: 30 * time.Second}, wait: 4 * time.Minute},
		{name: "503 with Retry-After two hours waits two hours", err: &refusal{status: 503, retry: 2 * time.Hour}, wait: 2 * time.Hour},
		{name: "a Retry-After of three days is held to 24 hours", err: &refusal{status: 429, retry: 72 * time.Hour}, wait: 24 * time.Hour},
		{name: "409 holds the epoch", err: &refusal{status: 409, msg: "clock seq 9 reused with another event"}, wait: 4 * time.Minute, conflict: true},
		{name: "a 409 that is not figscope's is an ordinary failure", err: &refusal{status: 409, msg: "<html> Error 1001 DNS resolution error"}, wait: 4 * time.Minute},
		{name: "a network error waits four minutes, less than the timer", err: errors.New(strings.Repeat("x", 1000)), wait: 4 * time.Minute},
		{name: "the second failure in a row waits ten", err: errors.New("x"), before: 1, wait: 10 * time.Minute},
		{name: "the third twenty", err: errors.New("x"), before: 2, wait: 20 * time.Minute},
		{name: "the fourth forty", err: errors.New("x"), before: 3, wait: 40 * time.Minute},
		{name: "the fifth an hour", err: errors.New("x"), before: 4, wait: time.Hour},
		{name: "the ten thousandth still an hour", err: errors.New("x"), before: 9999, wait: time.Hour},
	} {
		d := delivery{Failures: row.before}
		d.failed(row.err, now)
		if d.Failures != row.before+1 || len(d.LastError) > lastErrorMax || d.LastError == "" {
			t.Fatalf("%s: %+v", row.name, d)
		}
		if got := d.RetryAfter.Sub(now); got != row.wait {
			t.Fatalf("%s: waits %v, want %v", row.name, got, row.wait)
		}
		if (d.Conflict != "") != row.conflict {
			t.Fatalf("%s: conflict %q", row.name, d.Conflict)
		}
	}
}

func TestAnAckIsExactlyOneEpochAndSeq(t *testing.T) {
	for _, row := range []struct {
		vals []string
		ok   bool
	}{
		{[]string{"c0ffee 7"}, true},
		{[]string{"c0ffee 0"}, true},
		{nil, false},
		{[]string{"c0ffee 7", "c0ffee 7"}, false},
		{[]string{"c0ffee"}, false},
		{[]string{" 7"}, false},
		{[]string{"c0ffee -1"}, false},
		{[]string{"c0ffee 07"}, false},
		{[]string{"c0ffee 7 8"}, false},
		{[]string{"c0ffee 7, c0ffee 8"}, false},
		{[]string{strings.Repeat("e", 64) + " 7"}, true},
		{[]string{strings.Repeat("e", 65) + " 7"}, false},
		{[]string{"the-token 7"}, false},
		{[]string{strings.Repeat("\x1b", 4000)}, false},
	} {
		_, err := parseAck(row.vals, "the-token")
		if err != nil && (len(err.Error()) > 600 || strings.Contains(err.Error(), "the-token") || strings.Contains(err.Error(), "\x1b")) {
			t.Fatalf("%q: the error quotes the header unbounded, raw or with the token: %v", row.vals, err)
		}
		if (err == nil) != row.ok {
			t.Fatalf("%q: %v, valid wanted %v", row.vals, err, row.ok)
		}
	}
}

func TestQuotedTextHoldsNoPartOfTheToken(t *testing.T) {
	const tok = "sesame-opens-the-gate"
	for _, row := range []struct {
		name, text, want string
		clipped          bool
		limit            int
	}{
		{name: "the bare token", text: "denied " + tok + "\n for you", want: "denied [token] for you", limit: 200},
		{name: "a bearer value that is only part of the token", text: "Authorization: Bearer " + tok[:12], want: "Authorization: Bearer [token]", limit: 200},
		{name: "the limit falls inside the token", text: strings.Repeat("x", 30) + tok, want: strings.Repeat("x", 30) + "[t", limit: 32},
		{name: "the read limit fell inside the token", text: "echo " + tok + " " + tok[:9], want: "echo [token]", clipped: true, limit: 200},
	} {
		if got := quotable(row.text, tok, row.clipped, row.limit); got != row.want {
			t.Fatalf("%s: %q, want %q", row.name, got, row.want)
		}
	}
}

func TestTheSinkGoesOnlyToScopeIngestDirectly(t *testing.T) {
	if ingestURL != "https://scope-ingest.kelliher.info/v1/logs" {
		t.Fatalf("ingest URL %q", ingestURL)
	}
	s := newHTTPSink(ingestURL, "merlin", nil)
	if tr := s.client.Transport.(*http.Transport); tr.Proxy != nil {
		t.Fatal("the sink honours proxy settings")
	}
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	s.url = srv.URL + "/v1/logs"
	s.token = func(context.Context) (string, error) { return "t", nil }
	snap := &snapshot{Epoch: "e", Seq: 1, CompletedAt: time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)}
	_, err := s.Send(context.Background(), snap, nil)
	var r *refusal
	if !errors.As(err, &r) || r.status != http.StatusFound || hops.Load() != 1 {
		t.Fatalf("a redirect gave %v after %d hops, want a refusal and no second hop", err, hops.Load())
	}
}

func TestAnOversizedRecordIsRefusedBeforeTheTokenRuns(t *testing.T) {
	ran := false
	s := newHTTPSink("http://127.0.0.1:1/v1/logs", "merlin", func(context.Context) (string, error) { ran = true; return "t", nil })
	big := transition{Epoch: "e", Seq: 1, Key: strings.Repeat("k", recordByteMax)}
	if _, err := s.Send(context.Background(), nil, []transition{big}); err == nil || ran {
		t.Fatalf("oversized event: %v, token run %v", err, ran)
	}
}

func TestRetryAfterTakesSecondsOrADate(t *testing.T) {
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{"60": time.Minute, "1933": 1933 * time.Second, "7200": 2 * time.Hour, " 86400 ": 24 * time.Hour, "0": 0,
		"9223372036": 9223372036 * time.Second, "9223372037": math.MaxInt64, "18446744074": math.MaxInt64, "99999999999999999999": math.MaxInt64, "-99999999999999999999": 0,
		"Mon, 21 Dec 2026 07:10:00 GMT": 10 * time.Minute, "": 0, "soon": 0, "-5": 0, "Mon, 21 Dec 2026 06:00:00 GMT": 0} {
		if got := retryAfter(v, now); got != want {
			t.Fatalf("Retry-After %q: %v, want %v", v, got, want)
		}
	}
}

func TestDeliverModeFlagsAndNoFigaroCalls(t *testing.T) {
	s := newStubFigaro(t)
	clockDir := t.TempDir()
	for _, args := range [][]string{
		{"--deliver", "--clock", "--token-command", "exit 1"},
		{"--deliver", "--health", "--token-command", "exit 1"},
		{"--deliver", "--delivery", t.TempDir(), "--token-command", "exit 1"},
		{"--clock", "--token-command", "exit 1"},
		{"--clock", "--clock-state", clockDir},
		{"--delivery", t.TempDir()},
	} {
		if code, out := s.run(args...); code != exitUsage {
			t.Fatalf("%v exited %d: %s", args, code, out)
		}
	}
	if code, out := s.run("--deliver", "--clock-state", clockDir, "--token-command", "exit 1"); code != exitClean {
		t.Fatalf("--deliver with no outbox yet exited %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "calls.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("--deliver called figaro")
	}
	if entries, _ := os.ReadDir(clockDir); len(entries) != 0 {
		t.Fatalf("--deliver wrote into the clock's directory: %v", entries)
	}
}
