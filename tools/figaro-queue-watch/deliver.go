package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type regression struct {
	Acked int64 `json:"acked"`
	Got   int64 `json:"got"`
}

type delivery struct {
	Epoch      string      `json:"epoch"`
	Acked      int64       `json:"acked"`
	AckedTick  int64       `json:"acked_tick"`
	Sent       int64       `json:"sent"`
	Regressed  *regression `json:"regressed,omitempty"`
	Conflict   string      `json:"conflict,omitempty"`
	RetryAfter time.Time   `json:"retry_after,omitzero"`
	BatchMax   int         `json:"batch_max,omitempty"`
	Failures   int         `json:"failures"`
	LastError  string      `json:"last_error,omitempty"`
	CorruptAt  int64       `json:"corrupt_at,omitempty"`
}

const (
	retryAfterMax = 24 * time.Hour
	firstWait     = 4 * time.Minute
	backoffBase   = 5 * time.Minute
	backoffMax    = time.Hour
	lastErrorMax  = 300
	clockConflict = "clock seq "
)

type refusal struct {
	status int
	retry  time.Duration
	msg    string
}

func (r *refusal) Error() string { return fmt.Sprintf("scope-ingest answered %d: %s", r.status, r.msg) }

var errWaiting = errors.New("waiting after a failure: nothing sent, no token command run")

func backoff(failures int) time.Duration {
	if failures == 1 {
		return firstWait
	}
	wait := backoffBase
	for range failures - 1 {
		wait = min(2*wait, backoffMax)
	}
	return wait
}

func (d *delivery) failed(err error, now time.Time) {
	d.Failures++
	d.LastError = cut(err.Error(), lastErrorMax)
	wait := backoff(d.Failures)
	if r := (*refusal)(nil); errors.As(err, &r) {
		wait = max(wait, min(r.retry, retryAfterMax))
		if r.status == http.StatusConflict && strings.HasPrefix(r.msg, clockConflict) {
			d.Conflict = d.LastError
		}
	}
	d.RetryAfter = now.Add(wait).UTC()
}

func (d *delivery) taken(problem error) {
	d.Failures, d.LastError, d.RetryAfter = 0, "", time.Time{}
	if problem != nil {
		d.LastError = cut(problem.Error(), lastErrorMax)
	}
}

var errCorruptRecord = errors.New("delivery.json is corrupt")

func deliveryPath(dir string) string { return filepath.Join(dir, "delivery.json") }

func loadDelivery(dir, epoch string) (delivery, bool, error) {
	d := delivery{Epoch: epoch}
	raw, err := os.ReadFile(deliveryPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return d, false, nil
	}
	if err != nil {
		return d, false, err
	}
	var held delivery
	if err := json.Unmarshal(raw, &held); err != nil {
		return d, false, fmt.Errorf("%w: %v", errCorruptRecord, err)
	}
	if held.Epoch != epoch {
		d.RetryAfter, d.Failures, d.LastError = held.RetryAfter, held.Failures, held.LastError
		return d, false, nil
	}
	return held, true, nil
}

type sink interface {
	Send(ctx context.Context, snap *snapshot, batch []transition) (position, error)
}

type courier struct {
	box    outbox
	status string
	state  string
	sink   sink
	batch  int
	now    func() time.Time
	log    *log.Logger
}

func (c courier) note(format string, args ...any) {
	if c.log != nil {
		c.log.Printf(format, args...)
	}
}

func deliverOnce(clockDir, stateDir string, snk sink, logger *log.Logger) int {
	unlock, err := lock(stateDir)
	if errors.Is(err, errBusy) {
		logger.Print(err)
		return exitClean
	}
	if err != nil {
		logger.Print(err)
		return exitFault
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), deliverTimeout)
	defer cancel()
	post := courier{box: outbox{dir: filepath.Join(clockDir, "outbox")}, status: filepath.Join(clockDir, "status.json"), state: stateDir, sink: snk, now: time.Now}
	return deliver(ctx, post, logger)
}

func deliver(ctx context.Context, post courier, logger *log.Logger) int {
	post.log = logger
	err := post.flush(ctx)
	switch {
	case errors.Is(err, errWaiting):
		logger.Print(err)
		return exitClean
	case err != nil:
		logger.Printf("deliver: %v", err)
		return exitFault
	}
	if epoch, err := post.box.epoch(); err == nil {
		if d, _, err := loadDelivery(post.state, epoch); err == nil {
			logger.Printf("delivered: epoch %s acked through %d", epoch, d.Acked)
		}
	}
	return exitClean
}

func (c courier) snapshot(epoch string) (*snapshot, error) {
	st, found, err := loadStatus(c.status)
	if err != nil || !found || st.Epoch != epoch {
		return nil, err
	}
	snap := &snapshot{Host: st.Host, Epoch: st.Epoch, Seq: st.Seq, CompletedAt: st.CompletedAt, Sources: st.Sources}
	open := []openCondition{}
	for _, cond := range st.Conditions {
		open = append(open, openCondition{Key: cond.Key, Since: cond.FirstSeen})
	}
	snap.fit(open)
	return snap, nil
}

func (c courier) setAside(epoch string, problem error) (delivery, error) {
	tick, err := c.box.lastTick()
	if err != nil {
		return delivery{}, err
	}
	aside := deliveryPath(c.state) + ".corrupt"
	c.note("%v; set aside as %s, starting again from the pruned mark", problem, filepath.Base(aside))
	return delivery{Epoch: epoch, CorruptAt: tick}, os.Rename(deliveryPath(c.state), aside)
}

func (c courier) acked(epoch string) (position, error) {
	d, _, err := loadDelivery(c.state, epoch)
	if err != nil {
		return position{Epoch: epoch}, err
	}
	pruned, err := c.box.prunedThrough(epoch)
	return position{Epoch: epoch, Seq: max(d.Acked, pruned)}, err
}

func (c courier) unsent(epoch string, cur position) ([]transition, position, error) {
	for listed := 1; ; listed++ {
		seqs, err := c.box.seqs()
		if err != nil {
			return nil, cur, err
		}
		events, err := c.box.load(slices.DeleteFunc(seqs, func(seq int64) bool { return seq <= cur.Seq }))
		if !errors.Is(err, os.ErrNotExist) {
			return events, cur, err
		}
		if listed == 2 {
			return nil, cur, fmt.Errorf("an event above the pruned mark is gone: refusing to send a hole: %w", err)
		}
		pruned, err := c.box.prunedThrough(epoch)
		if err != nil {
			return nil, cur, err
		}
		cur.Seq = max(cur.Seq, pruned)
	}
}

func (c courier) flush(ctx context.Context) error {
	epoch, err := c.box.epoch()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	d, found, err := loadDelivery(c.state, epoch)
	if errors.Is(err, errCorruptRecord) {
		d, err = c.setAside(epoch, err)
	}
	if err != nil {
		return err
	}
	cur, err := c.acked(epoch)
	if err != nil {
		return err
	}
	seqs, err := c.box.seqs()
	if err != nil {
		return err
	}
	if !found && len(seqs) > 0 {
		d.Sent = seqs[len(seqs)-1]
	}
	snap, err := c.snapshot(epoch)
	if err != nil {
		return err
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if d.Conflict != "" {
		return fmt.Errorf("epoch %s is held after a 409 (%s): nothing is sent on it again; a new epoch is the only recovery", epoch, d.Conflict)
	}
	if limit := now().Add(retryAfterMax); d.RetryAfter.After(limit) {
		c.note("the stored wait ends %s, more than %s from now: cut to that", d.RetryAfter.Format(time.RFC3339), retryAfterMax)
		d.RetryAfter = limit.UTC()
		if err := writeJSONAtomic(deliveryPath(c.state), d); err != nil {
			return err
		}
	}
	if now().Before(d.RetryAfter) {
		return fmt.Errorf("%w, until %s", errWaiting, d.RetryAfter.Format(time.RFC3339))
	}
	save := func(err error) error {
		return errors.Join(err, writeJSONAtomic(deliveryPath(c.state), d))
	}
	fail := func(err error) error {
		d.failed(err, now())
		if r := (*refusal)(nil); errors.As(err, &r) && r.retry > retryAfterMax {
			c.note("the receiver asks for a wait of more than %s: held to that", retryAfterMax)
		}
		return save(err)
	}
	held := d.Regressed != nil
	room := cmp.Or(c.batch, requestRecordMax)
	if snap != nil {
		room--
	}
	if d.BatchMax > 0 {
		room = min(room, d.BatchMax)
	}
	var batch []transition
	events, cur, err := c.unsent(epoch, cur)
	if err != nil {
		return err
	}
	size := 0
	if snap != nil {
		size = snapshotRecord(snap).rowBytes()
	}
	for _, t := range events {
		if len(batch) == room {
			continue
		}
		if size += eventRecord(t.bounded()).rowBytes(); size > requestByteMax {
			room = len(batch)
			continue
		}
		if t.Seq != cur.Seq+int64(len(batch))+1 || t.Epoch != epoch {
			return fmt.Errorf("outbox holds %s %d where %d of epoch %s is next: refusing to send a hole", t.Epoch, t.Seq, cur.Seq+int64(len(batch))+1, epoch)
		}
		batch = append(batch, t.bounded())
	}
	stillHeld := fmt.Errorf("epoch %s: the receiver acked below %d and the events it lost are pruned here; events above %d are still sent so the receiver holds a gap, until a new epoch", epoch, cur.Seq, cur.Seq)
	if len(batch) == 0 && snap == nil {
		if held {
			return stillHeld
		}
		return nil
	}
	sent := cur.Seq
	if len(batch) > 0 {
		sent = batch[len(batch)-1].Seq
	}
	d.Sent = max(d.Sent, sent)
	if err := save(nil); err != nil {
		return fmt.Errorf("nothing sent, the record of a wait could not be kept: %w", err)
	}
	ack, err := c.sink.Send(ctx, snap, batch)
	if r := (*refusal)(nil); errors.As(err, &r) && r.status == http.StatusRequestEntityTooLarge && len(batch) > 0 {
		d.BatchMax = max(1, len(batch)/2)
	}
	if err != nil {
		return fail(err)
	}
	if ack.Epoch != epoch {
		return fail(fmt.Errorf("ack %d refused: it names another epoch than %s", ack.Seq, epoch))
	}
	if ack.Seq < 0 || ack.Seq > d.Sent {
		return fail(fmt.Errorf("ack %d refused: sent epoch %s through %d", ack.Seq, epoch, d.Sent))
	}
	if held {
		d.taken(stillHeld)
		return save(stillHeld)
	}
	pruned, err := c.box.prunedThrough(epoch)
	if err != nil {
		return err
	}
	if ack.Seq < cur.Seq && ack.Seq >= pruned {
		d.Acked = ack.Seq
		return fail(fmt.Errorf("the receiver fell back from %d to %d of epoch %s: events from %d are sent again", cur.Seq, ack.Seq, epoch, ack.Seq+1))
	}
	if ack.Seq < cur.Seq {
		d.Regressed = &regression{Acked: cur.Seq, Got: ack.Seq}
		err := fmt.Errorf("ack %d is below the recorded ack %d of epoch %s: ack_regressed", ack.Seq, cur.Seq, epoch)
		d.taken(err)
		return save(err)
	}
	d.Acked = ack.Seq
	if snap != nil && (ack.Seq >= sent || ack.Seq > cur.Seq) {
		d.AckedTick = snap.Seq
	}
	if d.BatchMax > 0 && len(batch) == d.BatchMax && ack.Seq >= sent {
		if d.BatchMax *= 2; d.BatchMax >= requestRecordMax {
			d.BatchMax = 0
		}
	}
	d.taken(nil)
	return save(nil)
}
