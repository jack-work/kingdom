package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type regression struct {
	Acked int64 `json:"acked"`
	Got   int64 `json:"got"`
}

type delivery struct {
	Epoch     string      `json:"epoch"`
	Acked     int64       `json:"acked"`
	Regressed *regression `json:"regressed,omitempty"`
}

func deliveryPath(dir string) string { return filepath.Join(dir, "delivery.json") }

func loadDelivery(dir, epoch string) (delivery, error) {
	d := delivery{Epoch: epoch}
	raw, err := os.ReadFile(deliveryPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	var held delivery
	if err := json.Unmarshal(raw, &held); err != nil {
		return d, fmt.Errorf("delivery record: %w", err)
	}
	if held.Epoch != epoch {
		return d, nil
	}
	return held, nil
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

func (c courier) acked(epoch string) (position, error) {
	d, err := loadDelivery(c.state, epoch)
	if err != nil {
		return position{Epoch: epoch}, err
	}
	pruned, err := c.box.prunedThrough(epoch)
	return position{Epoch: epoch, Seq: max(d.Acked, pruned)}, err
}

func (c courier) flush(ctx context.Context) error {
	epoch, err := c.box.epoch()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	d, err := loadDelivery(c.state, epoch)
	if err != nil {
		return err
	}
	cur, err := c.acked(epoch)
	if err != nil {
		return err
	}
	snap, err := c.snapshot(epoch)
	if err != nil {
		return err
	}
	held := d.Regressed != nil
	room := cmp.Or(c.batch, requestRecordMax)
	if snap != nil {
		room--
	}
	var batch []transition
	seqs, err := c.box.seqs()
	if err != nil {
		return err
	}
	events, err := c.box.load(seqs)
	if err != nil {
		return err
	}
	for _, t := range events {
		if t.Seq <= cur.Seq || len(batch) == room {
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
	ack, err := c.sink.Send(ctx, snap, batch)
	if err != nil {
		return err
	}
	sent := cur.Seq
	if len(batch) > 0 {
		sent = batch[len(batch)-1].Seq
	}
	if ack.Epoch != epoch || ack.Seq > sent {
		return fmt.Errorf("ack %s %d refused: sent epoch %s through %d", ack.Epoch, ack.Seq, epoch, sent)
	}
	if held {
		return stillHeld
	}
	if ack.Seq < cur.Seq {
		d.Regressed = &regression{Acked: cur.Seq, Got: ack.Seq}
		if err := writeJSONAtomic(deliveryPath(c.state), d); err != nil {
			return err
		}
		return fmt.Errorf("ack %d is below the recorded ack %d of epoch %s: ack_regressed", ack.Seq, cur.Seq, epoch)
	}
	if ack.Seq == d.Acked {
		return nil
	}
	d.Acked = ack.Seq
	return writeJSONAtomic(deliveryPath(c.state), d)
}
