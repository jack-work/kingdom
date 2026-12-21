package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const outboxKeep = 4096

type outbox struct {
	dir  string
	keep int
}

type position struct {
	Epoch string `json:"epoch"`
	Seq   int64  `json:"seq"`
}

type trimmed struct {
	Epoch   string `json:"epoch"`
	Through int64  `json:"through"`
}

func (o outbox) eventsDir() string   { return filepath.Join(o.dir, "events") }
func (o outbox) epochPath() string   { return filepath.Join(o.dir, "epoch") }
func (o outbox) trimmedPath() string { return filepath.Join(o.dir, "trimmed.json") }
func (o outbox) ackedPath() string   { return filepath.Join(o.dir, "acked.json") }
func (o outbox) eventPath(seq int64) string {
	return filepath.Join(o.eventsDir(), fmt.Sprintf("%012d.json", seq))
}

func (o outbox) epoch() (string, error) {
	raw, err := os.ReadFile(o.epochPath())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func (o outbox) ensureEpoch() (string, error) {
	epoch, err := o.epoch()
	if err == nil && epoch != "" {
		return epoch, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.RemoveAll(o.eventsDir()); err != nil {
		return "", err
	}
	for _, stale := range []string{o.trimmedPath(), o.ackedPath()} {
		if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	id := make([]byte, 16)
	rand.Read(id)
	epoch = hex.EncodeToString(id)
	return epoch, writeFileAtomic(o.epochPath(), []byte(epoch+"\n"))
}

func (o outbox) seqs() ([]int64, error) {
	names, err := os.ReadDir(o.eventsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, e := range names {
		stem, ok := strings.CutSuffix(e.Name(), ".json")
		if seq, err := strconv.ParseInt(stem, 10, 64); ok && err == nil {
			out = append(out, seq)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (o outbox) event(seq int64) (transition, error) {
	var t transition
	raw, err := os.ReadFile(o.eventPath(seq))
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("event %d: %w", seq, err)
	}
	return t, nil
}

func (o outbox) trimmed() (trimmed, error) {
	var t trimmed
	raw, err := os.ReadFile(o.trimmedPath())
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	return t, json.Unmarshal(raw, &t)
}

func (o outbox) head() (position, error) {
	epoch, err := o.ensureEpoch()
	if err != nil {
		return position{}, err
	}
	seqs, err := o.seqs()
	if err != nil {
		return position{}, err
	}
	cut, err := o.trimmed()
	if err != nil {
		return position{}, err
	}
	p := position{Epoch: epoch}
	if cut.Epoch == epoch {
		p.Seq = cut.Through
	}
	if len(seqs) > 0 {
		p.Seq = max(p.Seq, seqs[len(seqs)-1])
	}
	acked, err := courier{box: o}.acked(epoch)
	if err != nil {
		return position{}, err
	}
	p.Seq = max(p.Seq, acked.Seq)
	return p, nil
}

func (o outbox) append(moves []transition, tick int64, now time.Time) ([]transition, error) {
	if len(moves) == 0 {
		return nil, nil
	}
	head, err := o.head()
	if err != nil {
		return nil, err
	}
	seqs, err := o.seqs()
	if err != nil {
		return nil, err
	}
	events, err := o.load(seqs)
	if err != nil {
		return nil, err
	}
	latest := map[string]string{}
	for _, t := range events {
		latest[t.Key] = t.Transition
	}
	var written []transition
	seq := head.Seq
	for _, t := range moves {
		if latest[t.Key] == t.Transition {
			continue
		}
		seq++
		t.Epoch, t.Seq, t.Tick, t.At = head.Epoch, seq, tick, now
		if err := writeJSONAtomic(o.eventPath(seq), t); err != nil {
			return written, err
		}
		latest[t.Key] = t.Transition
		written = append(written, t)
		events = append(events, t)
	}
	return written, o.trim(head.Epoch, events)
}

func (o outbox) load(seqs []int64) ([]transition, error) {
	var out []transition
	for _, seq := range seqs {
		t, err := o.event(seq)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func stillOpen(events []transition) map[int64]bool {
	latest := map[string]transition{}
	for _, t := range events {
		latest[t.Key] = t
	}
	out := map[int64]bool{}
	for _, t := range latest {
		if t.Transition == opened {
			out[t.Seq] = true
		}
	}
	return out
}

func (o outbox) unresolved() ([]transition, int64, error) {
	seqs, err := o.seqs()
	if err != nil {
		return nil, 0, err
	}
	events, err := o.load(seqs)
	if err != nil {
		return nil, 0, err
	}
	keep := stillOpen(events)
	var open []transition
	var tick int64
	for _, t := range events {
		tick = max(tick, t.Tick)
		if keep[t.Seq] {
			open = append(open, t)
		}
	}
	return open, tick, nil
}

func (o outbox) trim(epoch string, events []transition) error {
	if o.keep <= 0 || len(events) <= o.keep {
		return nil
	}
	pinned := stillOpen(events)
	var drop []int64
	for _, t := range events {
		if len(drop) == len(events)-o.keep {
			break
		}
		if !pinned[t.Seq] {
			drop = append(drop, t.Seq)
		}
	}
	if len(drop) == 0 {
		return nil
	}
	cut, err := o.trimmed()
	if err != nil {
		return err
	}
	through := drop[len(drop)-1]
	if cut.Epoch == epoch {
		through = max(through, cut.Through)
	}
	if err := writeJSONAtomic(o.trimmedPath(), trimmed{Epoch: epoch, Through: through}); err != nil {
		return err
	}
	for _, seq := range drop {
		if err := os.Remove(o.eventPath(seq)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

type sink interface {
	Send(ctx context.Context, batch []transition) (position, error)
}

type courier struct {
	box   outbox
	sink  sink
	batch int
}

func (c courier) acked(epoch string) (position, error) {
	cur := position{Epoch: epoch}
	raw, err := os.ReadFile(c.box.ackedPath())
	if errors.Is(err, os.ErrNotExist) {
		return cur, nil
	}
	if err != nil {
		return cur, err
	}
	var held position
	if err := json.Unmarshal(raw, &held); err != nil {
		return cur, fmt.Errorf("cursor: %w", err)
	}
	if held.Epoch == epoch {
		cur = held
	}
	return cur, nil
}

func (c courier) flush(ctx context.Context) error {
	epoch, err := c.box.epoch()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cur, err := c.acked(epoch)
	if err != nil {
		return err
	}
	var batch []transition
	cut, err := c.box.trimmed()
	if err != nil {
		return err
	}
	if cut.Epoch == epoch && cur.Seq < cut.Through {
		key := fmt.Sprintf("outbox/%d-%d/trimmed", cur.Seq+1, cut.Through)
		batch = append(batch, transition{Epoch: epoch, Seq: cut.Through, Key: key, Queue: "outbox", Condition: "trimmed", Transition: "gap"})
	}
	seqs, err := c.box.seqs()
	if err != nil {
		return err
	}
	events, err := c.box.load(seqs)
	if err != nil {
		return err
	}
	for _, t := range events {
		if t.Seq > cur.Seq && len(batch) < cmp.Or(c.batch, 2000) {
			batch = append(batch, t)
		}
	}
	if len(batch) == 0 {
		return nil
	}
	slices.SortStableFunc(batch, func(a, b transition) int { return cmp.Compare(a.Seq, b.Seq) })
	ack, err := c.sink.Send(ctx, batch)
	if err != nil {
		return err
	}
	sent := batch[len(batch)-1].Seq
	if ack.Epoch != epoch || ack.Seq > sent {
		return fmt.Errorf("ack %s %d refused: sent epoch %s through %d", ack.Epoch, ack.Seq, epoch, sent)
	}
	if ack.Seq <= cur.Seq {
		return nil
	}
	if err := writeJSONAtomic(c.box.ackedPath(), ack); err != nil {
		return err
	}
	pinned := stillOpen(events)
	for _, seq := range seqs {
		if seq > ack.Seq {
			break
		}
		if pinned[seq] {
			continue
		}
		if err := os.Remove(c.box.eventPath(seq)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
