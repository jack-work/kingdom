package main

import (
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
	if err := os.Remove(o.trimmedPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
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
	latest := map[string]string{}
	for _, seq := range seqs {
		t, err := o.event(seq)
		if err != nil {
			return nil, err
		}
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
		seqs = append(seqs, seq)
	}
	return written, o.trim(head.Epoch, seqs)
}

func (o outbox) trim(epoch string, seqs []int64) error {
	if o.keep <= 0 || len(seqs) <= o.keep {
		return nil
	}
	drop := seqs[:len(seqs)-o.keep]
	if err := writeJSONAtomic(o.trimmedPath(), trimmed{Epoch: epoch, Through: drop[len(drop)-1]}); err != nil {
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
	Deliver(ctx context.Context, t transition) error
}

type courier struct {
	box    outbox
	cursor string
	sink   sink
}

func (c courier) flush(ctx context.Context) error {
	epoch, err := c.box.epoch()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var cur position
	if raw, err := os.ReadFile(c.cursor); err == nil {
		if err := json.Unmarshal(raw, &cur); err != nil {
			return fmt.Errorf("cursor: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cur.Epoch != epoch {
		cur = position{Epoch: epoch}
	}
	advance := func(t transition) error {
		if err := c.sink.Deliver(ctx, t); err != nil {
			return fmt.Errorf("%s %s: %w", t.Key, t.Transition, err)
		}
		cur.Seq = t.Seq
		return writeJSONAtomic(c.cursor, cur)
	}
	cut, err := c.box.trimmed()
	if err != nil {
		return err
	}
	if cut.Epoch == epoch && cur.Seq < cut.Through {
		key := fmt.Sprintf("outbox/%d-%d/trimmed", cur.Seq+1, cut.Through)
		if err := advance(transition{Epoch: epoch, Seq: cut.Through, Key: key, Queue: "outbox", Condition: "trimmed", Transition: "gap"}); err != nil {
			return err
		}
	}
	seqs, err := c.box.seqs()
	if err != nil {
		return err
	}
	for _, seq := range seqs {
		if seq <= cur.Seq {
			continue
		}
		t, err := c.box.event(seq)
		if err != nil {
			return err
		}
		if err := advance(t); err != nil {
			return err
		}
	}
	return nil
}
