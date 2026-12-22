package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	statusSchema    = 1
	ackMissingTicks = 3
	opened          = "open"
	resolved        = "resolve"
	ackMissing      = "ack_missing"
	ackCorrupt      = "ack_record_corrupt"
)

type condition struct {
	Key       string    `json:"key"`
	Condition string    `json:"condition"`
	Queue     string    `json:"queue"`
	Entry     string    `json:"entry"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

type status struct {
	Schema        int                      `json:"schema"`
	CompletedAt   time.Time                `json:"completed_at"`
	Seq           int64                    `json:"seq"`
	Host          string                   `json:"host"`
	Epoch         string                   `json:"epoch"`
	EventsThrough int64                    `json:"events_through"`
	AckTick       int64                    `json:"ack_tick,omitempty"`
	Receipts      map[string]receiptMemory `json:"receipts"`
	Sources       map[string]string        `json:"sources"`
	Counts        map[string]int           `json:"counts"`
	Conditions    []condition              `json:"conditions"`
}

type transition struct {
	Epoch      string    `json:"epoch"`
	Seq        int64     `json:"seq"`
	Tick       int64     `json:"tick"`
	Key        string    `json:"key"`
	Queue      string    `json:"queue"`
	Entry      string    `json:"entry"`
	Condition  string    `json:"condition"`
	Transition string    `json:"transition"`
	At         time.Time `json:"at"`
	KeySHA256  string    `json:"key_sha256,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
}

type clock struct {
	read     fleetReader
	dir      string
	delivery string
	failover string
	seats    string
	host     string
	backlog  int
	now      func() time.Time
	log      *log.Logger
}

func (c *clock) statusPath() string { return filepath.Join(c.dir, "status.json") }

func (c *clock) tick(ctx context.Context, m manifest, problems int) int {
	now := c.now().UTC()
	box := outbox{dir: filepath.Join(c.dir, "outbox")}
	recovered, err := box.recoverEpoch()
	if err != nil {
		c.log.Printf("outbox: %v; nothing deleted", err)
		return exitFault
	}
	if recovered != "" {
		c.log.Printf("outbox: epoch file lost; recovered epoch %s from the events and cursor it holds", recovered)
	}
	prev, found, err := loadStatus(c.statusPath())
	if errors.Is(err, errCorruptStatus) {
		aside := fmt.Sprintf("%s.corrupt-%s", c.statusPath(), now.Format("20060102T150405Z"))
		c.log.Printf("%v; set aside as %s, rebuilding from the outbox", err, filepath.Base(aside))
		if err := os.Rename(c.statusPath(), aside); err != nil {
			c.log.Printf("status: %v", err)
			return exitFault
		}
	} else if err != nil {
		c.log.Printf("status: %v", err)
		return exitFault
	}
	if !found {
		if _, err := box.epoch(); err == nil {
			return c.rebuild(box, m, now, status{Receipts: map[string]receiptMemory{}})
		}
	} else if prev.Epoch != "" {
		head, err := box.head()
		if err != nil {
			c.log.Printf("outbox: %v", err)
			return exitFault
		}
		if head.Epoch == prev.Epoch && head.Seq != prev.EventsThrough {
			c.log.Printf("status.json is through event %d of epoch %s, the outbox through %d: rebuilding from the outbox", prev.EventsThrough, prev.Epoch, head.Seq)
			return c.rebuild(box, m, now, prev)
		}
		if head.Epoch != prev.Epoch && head.Seq > 0 {
			c.log.Printf("status.json names epoch %s, but epoch %s already holds events through %d, so its first tick ran: rebuilding from the outbox", prev.Epoch, head.Epoch, head.Seq)
			return c.rebuild(box, m, now, prev)
		}
	}
	seen := observe(ctx, c.read, m, problems, now)
	seats, err := loadRoleSeats(c.seats)
	if err != nil {
		c.log.Print(err)
		seen.Missing = append(seen.Missing, roleSeatsSource)
	}
	seen.known[roleSeatsSource] = err == nil
	c.judgeFailover(&seen, now)
	judge := &receiptJudge{read: c.read, seats: seats, listed: seen.listed, now: now, budget: logReadsPerTick}
	memory := judge.judge(ctx, &seen, prev.Receipts)
	epoch, err := box.ensureEpoch()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	dl, ackFault := c.takeAck(box, epoch)
	unacked, err := box.unacked(dl.Acked)
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	seen.tallies["outbox.unacked"] = unacked
	if recovered != "" {
		seen.tallies["outbox.epoch_recovered"] = 1
	}
	if unacked >= c.backlog {
		seen.issue("over_cap", "outbox", "unacked")
	}
	if dl.Regressed != nil {
		seen.issue("ack_regressed", "outbox", "ack")
	}
	if errors.Is(ackFault, errCorruptRecord) {
		seen.issue(ackCorrupt, "outbox", "ack")
	}
	ackTick, err := c.judgeDelivery(&seen, box, prev, found, dl)
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	conds, moves := reconcile(prev.Conditions, seen, now)
	if found && prev.Epoch != "" && prev.Epoch != epoch {
		moves = append(reopened(prev.Conditions, now), moves...)
	}
	recorded, err := box.lastTick()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	tick := max(prev.Seq, recorded) + 1
	written, err := box.append(moves, tick, now)
	if err != nil {
		c.log.Printf("outbox: %v; status kept at seq %d so the next tick retries", err, prev.Seq)
		return exitFault
	}
	for _, t := range written {
		c.log.Printf("would alert: %s %s", t.Key, t.Transition)
	}
	head, err := box.head()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	if err := box.recordTick(tick); err != nil {
		c.log.Printf("outbox: %v; status kept at seq %d so the next tick retries", err, prev.Seq)
		return exitFault
	}
	next := status{Schema: statusSchema, Host: c.host, CompletedAt: now, Seq: tick, Epoch: head.Epoch, EventsThrough: head.Seq, Sources: sources(seen), Counts: counts(seen, conds), Conditions: conds, Receipts: memory, AckTick: ackTick}
	code := exitClean
	if recovered != "" || ackFault != nil {
		code = exitFault
	}
	if err := writeJSONAtomic(c.statusPath(), next); err != nil {
		c.log.Printf("status: %v", err)
		code = exitFault
	}
	for _, name := range slices.Sorted(maps.Keys(next.Sources)) {
		if next.Sources[name] != "ok" {
			c.log.Printf("source %s unknown", name)
			code = exitFault
		}
	}
	return code
}

func (c *clock) judgeDelivery(seen *summary, box outbox, prev status, found bool, dl delivery) (int64, error) {
	if c.delivery == "" {
		return 0, nil
	}
	recorded, err := box.lastTick()
	if err != nil {
		return 0, err
	}
	tick := max(prev.Seq, recorded) + 1
	var since int64
	if found && prev.Epoch == dl.Epoch && prev.AckTick > 0 {
		since = prev.AckTick
	}
	if dl.AckedTick < tick {
		since = max(since, dl.AckedTick)
	} else {
		c.log.Printf("delivery: the record's acked_tick %d is not before tick %d: not trusted", dl.AckedTick, tick)
	}
	if since == 0 {
		since = tick
	}
	behind := tick - since
	seen.tallies["delivery.acked"] = int(dl.Acked)
	seen.tallies["delivery.behind_ticks"] = int(behind)
	if behind > ackMissingTicks {
		seen.issue(ackMissing, "outbox", "ack")
	}
	if dl.Conflict != "" {
		seen.issue("ack_conflict", "outbox", "ack")
	}
	holed, err := box.holed(dl.Epoch, dl.Acked)
	if err != nil {
		return 0, err
	}
	if holed {
		seen.issue("outbox_hole", "outbox", "events")
	}
	if dl.CorruptAt > 0 && tick-dl.CorruptAt <= 1 {
		seen.issue(ackCorrupt, "outbox", "ack")
	}
	return since, nil
}

func (c *clock) takeAck(box outbox, epoch string) (delivery, error) {
	if c.delivery == "" {
		return delivery{Epoch: epoch}, nil
	}
	dl, _, err := loadDelivery(c.delivery, epoch)
	if err != nil {
		c.log.Printf("delivery: %v; nothing pruned", err)
		return dl, err
	}
	if err := box.prune(position{Epoch: epoch, Seq: dl.Acked}); err != nil {
		c.log.Printf("outbox: %v", err)
		return dl, err
	}
	return dl, nil
}

func (c *clock) rebuild(box outbox, m manifest, now time.Time, prev status) int {
	open, lastTick, err := box.unresolved()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	seen := newSummary(now)
	for _, name := range []string{rosterSource, providerSource, manifestSource, roleSeatsSource} {
		seen.known[name] = false
	}
	for _, q := range m.Queues {
		seen.known[q.Name] = false
	}
	var conds []condition
	for _, t := range open {
		conds = append(conds, condition{Key: t.Key, Condition: t.Condition, Queue: t.Queue, Entry: t.Entry, FirstSeen: t.At, LastSeen: t.At})
	}
	slices.SortFunc(conds, func(a, b condition) int { return strings.Compare(a.Key, b.Key) })
	head, err := box.head()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	recorded, err := box.lastTick()
	if err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	tick := max(lastTick, recorded) + 1
	if err := box.recordTick(tick); err != nil {
		c.log.Printf("outbox: %v", err)
		return exitFault
	}
	next := status{Schema: statusSchema, Host: c.host, CompletedAt: now, Seq: tick, Epoch: head.Epoch, EventsThrough: head.Seq, Sources: sources(seen), Counts: counts(seen, conds), Conditions: conds, Receipts: prev.Receipts}
	if c.delivery != "" {
		next.AckTick = ackTickAfterRebuild(prev, head.Epoch, open)
	}
	if err := writeJSONAtomic(c.statusPath(), next); err != nil {
		c.log.Printf("status: %v", err)
	}
	c.log.Printf("status rebuilt with %d open conditions from the outbox; every source unknown this tick", len(conds))
	return exitFault
}

func ackTickAfterRebuild(prev status, epoch string, open []transition) int64 {
	if prev.Epoch == epoch && prev.AckTick > 0 {
		return prev.AckTick
	}
	for _, t := range open {
		if t.Condition == ackMissing {
			return max(1, t.Tick-ackMissingTicks-1)
		}
	}
	return 0
}

func reconcile(prev []condition, seen summary, now time.Time) ([]condition, []transition) {
	current := map[string]finding{}
	for _, f := range seen.findings {
		current[f.key()] = f
	}
	var next []condition
	var moves []transition
	for _, c := range prev {
		ok, tracked := seen.known[c.Queue]
		seated, judged := seen.known[roleSeatsSource]
		switch _, still := current[c.Key]; {
		case tracked && !ok, judged && !seated && slices.Contains(classJudged, c.Condition):
			next = append(next, c)
		case still:
			c.LastSeen = now
			next = append(next, c)
		default:
			moves = append(moves, transition{Key: c.Key, Queue: c.Queue, Entry: c.Entry, Condition: c.Condition, Transition: resolved, At: now})
		}
		delete(current, c.Key)
	}
	for key, f := range current {
		next = append(next, condition{Key: key, Condition: f.Condition, Queue: f.Queue, Entry: f.Entry, FirstSeen: now, LastSeen: now})
		moves = append(moves, transition{Key: key, Queue: f.Queue, Entry: f.Entry, Condition: f.Condition, Transition: opened, At: now})
	}
	slices.SortFunc(next, func(a, b condition) int { return strings.Compare(a.Key, b.Key) })
	slices.SortFunc(moves, func(a, b transition) int { return strings.Compare(a.Key, b.Key) })
	return next, moves
}

func reopened(conds []condition, now time.Time) []transition {
	var out []transition
	for _, c := range conds {
		out = append(out, transition{Key: c.Key, Queue: c.Queue, Entry: c.Entry, Condition: c.Condition, Transition: opened, At: now})
	}
	slices.SortFunc(out, func(a, b transition) int { return strings.Compare(a.Key, b.Key) })
	return out
}

func sources(seen summary) map[string]string {
	out := map[string]string{}
	for name, ok := range seen.known {
		out[name] = "unknown"
		if ok {
			out[name] = "ok"
		}
	}
	return out
}

func counts(seen summary, conds []condition) map[string]int {
	out := map[string]int{"seats": seen.Seats, "conditions": len(conds)}
	for q, n := range seen.Open {
		out["open."+q] = n
	}
	for k, n := range seen.Traffic {
		out["requests."+k] = n
	}
	maps.Copy(out, seen.tallies)
	return out
}

var errCorruptStatus = errors.New("status.json is corrupt")

func loadStatus(path string) (status, bool, error) {
	var s status
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return status{}, false, fmt.Errorf("%w: %v", errCorruptStatus, err)
	}
	if s.Schema != statusSchema {
		return status{}, false, fmt.Errorf("%w: schema %d, want %d", errCorruptStatus, s.Schema, statusSchema)
	}
	return s, true, nil
}

func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(raw, '\n'))
}

func writeFileAtomic(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func clockTick(m manifest, problems int, seats, dir, delivery, failover string, logger *log.Logger) int {
	unlock, err := lock(dir)
	if errors.Is(err, errBusy) {
		logger.Print(err)
		return exitClean
	}
	if err != nil {
		logger.Print(err)
		return exitFault
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	host, _ := os.Hostname()
	c := &clock{read: readCLI{cli{bin: cmp.Or(m.Figaro, "figaro")}}, dir: dir, delivery: delivery, failover: failover, seats: seats, host: host, backlog: backlogCap, now: time.Now, log: logger}
	return c.tick(ctx, m, problems)
}
