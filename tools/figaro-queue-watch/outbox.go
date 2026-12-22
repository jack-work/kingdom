package main

import (
	"crypto/rand"
	"crypto/sha256"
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
	"unicode/utf8"
)

const (
	backlogCap       = 4096
	requestRecordMax = 2000
	recordByteMax    = 1024
	snapshotBodyMax  = recordByteMax - 256
	eventBodyMax     = recordByteMax - 256
)

type outbox struct {
	dir string
}

type position struct {
	Epoch string `json:"epoch"`
	Seq   int64  `json:"seq"`
}

func (o outbox) eventsDir() string  { return filepath.Join(o.dir, "events") }
func (o outbox) epochPath() string  { return filepath.Join(o.dir, "epoch") }
func (o outbox) prunedPath() string { return filepath.Join(o.dir, "pruned") }
func (o outbox) tickPath() string   { return filepath.Join(o.dir, "tick") }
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
	held, err := o.heldEpoch()
	if err != nil {
		return "", err
	}
	if held != "" {
		return "", fmt.Errorf("the outbox holds epoch %s but its epoch file is gone", held)
	}
	id := make([]byte, 16)
	rand.Read(id)
	epoch = hex.EncodeToString(id)
	return epoch, writeFileAtomic(o.epochPath(), []byte(epoch+"\n"))
}

func (o outbox) heldEpoch() (string, error) {
	seqs, err := o.seqs()
	if err != nil {
		return "", err
	}
	events, err := o.load(seqs)
	if err != nil {
		return "", err
	}
	epoch := ""
	for _, t := range events {
		if t.Epoch == "" || epoch != "" && t.Epoch != epoch {
			return "", fmt.Errorf("event %d names epoch %q after %q", t.Seq, t.Epoch, epoch)
		}
		epoch = t.Epoch
	}
	if epoch != "" {
		return epoch, nil
	}
	p, err := o.prunedMark()
	return p.Epoch, err
}

func (o outbox) prunedMark() (position, error) {
	var p position
	raw, err := os.ReadFile(o.prunedPath())
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("pruned mark: %w", err)
	}
	return p, nil
}

func (o outbox) prunedThrough(epoch string) (int64, error) {
	p, err := o.prunedMark()
	if err != nil || p.Epoch != epoch {
		return 0, err
	}
	return p.Seq, nil
}

func (o outbox) recoverEpoch() (string, error) {
	if epoch, err := o.epoch(); err == nil && epoch != "" || err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	held, err := o.heldEpoch()
	if err != nil || held == "" {
		return "", err
	}
	return held, writeFileAtomic(o.epochPath(), []byte(held+"\n"))
}

func (o outbox) lastTick() (int64, error) {
	raw, err := os.ReadFile(o.tickPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}

func (o outbox) recordTick(tick int64) error {
	return writeFileAtomic(o.tickPath(), []byte(strconv.FormatInt(tick, 10)+"\n"))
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

func (o outbox) head() (position, error) {
	epoch, err := o.ensureEpoch()
	if err != nil {
		return position{}, err
	}
	seqs, err := o.seqs()
	if err != nil {
		return position{}, err
	}
	p := position{Epoch: epoch}
	if len(seqs) > 0 {
		p.Seq = max(p.Seq, seqs[len(seqs)-1])
	}
	pruned, err := o.prunedThrough(epoch)
	if err != nil {
		return position{}, err
	}
	p.Seq = max(p.Seq, pruned)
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
	return written, nil
}

func (o outbox) unacked(acked int64) (int, error) {
	epoch, err := o.ensureEpoch()
	if err != nil {
		return 0, err
	}
	pruned, err := o.prunedThrough(epoch)
	if err != nil {
		return 0, err
	}
	seqs, err := o.seqs()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, seq := range seqs {
		if seq > max(acked, pruned) {
			n++
		}
	}
	return n, nil
}

func (o outbox) holed(epoch string, acked int64) (bool, error) {
	pruned, err := o.prunedThrough(epoch)
	if err != nil {
		return false, err
	}
	seqs, err := o.seqs()
	if err != nil {
		return false, err
	}
	next := max(acked, pruned) + 1
	for _, seq := range seqs {
		if seq < next {
			continue
		}
		if seq > next {
			return true, nil
		}
		next++
	}
	return false, nil
}

func (o outbox) prune(ack position) error {
	head, err := o.head()
	if err != nil {
		return err
	}
	pruned, err := o.prunedThrough(head.Epoch)
	if err != nil || ack.Epoch != head.Epoch || ack.Seq <= pruned {
		return err
	}
	if ack.Seq > head.Seq {
		return fmt.Errorf("the delivery agent acks %d of epoch %s, past the outbox head %d: nothing pruned", ack.Seq, ack.Epoch, head.Seq)
	}
	seqs, err := o.seqs()
	if err != nil {
		return err
	}
	events, err := o.load(seqs)
	if err != nil {
		return err
	}
	if err := writeJSONAtomic(o.prunedPath(), ack); err != nil {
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
		if err := os.Remove(o.eventPath(seq)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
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

type snapshot struct {
	Host        string            `json:"host"`
	Epoch       string            `json:"epoch"`
	Seq         int64             `json:"seq"`
	CompletedAt time.Time         `json:"completed_at"`
	Sources     map[string]string `json:"sources"`
	OpenCount   int               `json:"open_count"`
	OpenDigest  string            `json:"open_digest"`
	Open        []openCondition   `json:"open"`
	Truncated   bool              `json:"truncated,omitempty"`
}

func (s *snapshot) fit(open []openCondition) {
	s.OpenCount, s.Open, s.Truncated = len(open), []openCondition{}, false
	sum := sha256.New()
	for _, o := range open {
		fmt.Fprintf(sum, "%s %s\n", o.Key, o.Since.UTC().Format(time.RFC3339Nano))
	}
	s.OpenDigest = hex.EncodeToString(sum.Sum(nil))
	if s.Open = open; bodySize(s) <= snapshotBodyMax {
		return
	}
	s.Open, s.Truncated = []openCondition{}, true
	if bodySize(s) > snapshotBodyMax {
		unknown := map[string]string{}
		for name, state := range s.Sources {
			if state != "ok" {
				unknown[name] = state
			}
		}
		s.Sources = unknown
	}
	size := bodySize(s)
	for _, o := range open {
		item, _ := json.Marshal(o)
		extra := quotedLen(item) - 2
		if len(s.Open) > 0 {
			extra++
		}
		if size+extra > snapshotBodyMax {
			break
		}
		s.Open, size = append(s.Open, o), size+extra
	}
}

func (t transition) bounded() transition {
	if raw, _ := json.Marshal(t); quotedLen(raw) <= eventBodyMax {
		return t
	}
	full := t
	sum := sha256.Sum256([]byte(full.Key))
	t.KeySHA256, t.Truncated = hex.EncodeToString(sum[:]), true
	t.Condition = cut(full.Condition, 64)
	for limit := 64; ; limit /= 2 {
		t.Queue, t.Entry = cut(full.Queue, limit), cut(full.Entry, limit)
		t.Key = t.Queue + "/" + t.Entry + "/" + t.Condition
		if raw, _ := json.Marshal(t); quotedLen(raw) <= eventBodyMax || limit == 0 {
			return t
		}
	}
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func bodySize(s *snapshot) int {
	raw, _ := json.Marshal(s)
	return quotedLen(raw)
}

func quotedLen(raw []byte) int {
	q, _ := json.Marshal(string(raw))
	return len(q)
}

type openCondition struct {
	Key   string    `json:"key"`
	Since time.Time `json:"since"`
}
