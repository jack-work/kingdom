package main

import (
	"context"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		kept   []int64
		pruned int64
		bad    bool
	}{
		{name: "no delivery record: nothing pruned", kept: []int64{1, 2, 3, 4, 5}},
		{name: "another epoch's record: nothing pruned", record: &delivery{Epoch: "0ther", Acked: 5}, kept: []int64{1, 2, 3, 4, 5}},
		{name: "ack 3: 1 to 3 pruned, the mark written", record: &delivery{Epoch: head.Epoch, Acked: 3}, kept: []int64{4, 5}, pruned: 3},
		{name: "ack past the head: refused, nothing more pruned", record: &delivery{Epoch: head.Epoch, Acked: 9}, kept: []int64{4, 5}, pruned: 3, bad: true},
		{name: "ack below the mark: nothing changes", record: &delivery{Epoch: head.Epoch, Acked: 2}, kept: []int64{4, 5}, pruned: 3},
		{name: "ack 5: the still-open 5 stays pinned", record: &delivery{Epoch: head.Epoch, Acked: 5}, kept: []int64{5}, pruned: 5},
	} {
		if row.record != nil {
			if err := writeJSONAtomic(deliveryPath(deliver), row.record); err != nil {
				t.Fatal(err)
			}
		}
		if _, bad := c.takeAck(box, head.Epoch); bad != row.bad {
			t.Fatalf("%s: fault %v, want %v; log %q", row.name, bad, row.bad, logs.String())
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
