package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

const (
	showDropped = 24 * time.Hour
	ledgerFile  = "ledger.json"
	statusFile  = "status.json"
	pausedFile  = "paused"
	lockFile    = "lock"
	forgetPast  = 7 * 24 * time.Hour
)

var (
	errBusy      = errors.New("another run holds the lock")
	errNoLedger  = errors.New("there is no ledger")
	errBadLedger = errors.New("the ledger is corrupt")
)

type step string

const (
	stepSeen     step = "seen"
	stepAsked    step = "asked"
	stepMoving   step = "moving"
	stepMoved    step = "moved"
	stepFailed   step = "failed"
	stepTold     step = "told"
	stepClosed   step = "closed"
	stepStranded step = "stranded"
)

type entry struct {
	Role    string    `json:"role"`
	Aria    string    `json:"aria"`
	Failure string    `json:"failure"`
	Failed  time.Time `json:"failed"`
	Cause   string    `json:"cause,omitempty"`
	Step    step      `json:"step"`
	At      time.Time `json:"at"`
	AskedAt time.Time `json:"asked_at,omitzero"`
	Late    bool      `json:"late_told,omitempty"`
	From    string    `json:"from,omitempty"`
	To      string    `json:"to,omitempty"`
	Outfit  string    `json:"outfit,omitempty"`
	Tries   int       `json:"tries,omitempty"`
	Shadow  bool      `json:"shadow,omitempty"`
}

type line struct {
	Key    string    `json:"key"`
	Role   string    `json:"role,omitempty"`
	Aria   string    `json:"aria,omitempty"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Sent   int       `json:"sent,omitempty"`
	Copied bool      `json:"copied,omitempty"`
	About  *subject  `json:"about,omitempty"`
	CopyOf string    `json:"copy_of,omitempty"`
}

type subject struct {
	Role     string `json:"role"`
	Aria     string `json:"aria"`
	Failure  string `json:"failure"`
	Provider string `json:"provider"`
}

type report struct {
	Seat   string `json:"seat"`
	Aria   string `json:"aria,omitempty"`
	Cause  string `json:"cause,omitempty"`
	To     string `json:"to,omitempty"`
	Note   string `json:"note,omitempty"`
	Shadow bool   `json:"shadow,omitempty"`
}

type dropped struct {
	To     string    `json:"to"`
	Why    string    `json:"why"`
	At     time.Time `json:"at"`
	Unsure bool      `json:"may_have_arrived,omitempty"`
}

type ledger struct {
	Entries       map[string]*entry `json:"entries"`
	Moves         []time.Time       `json:"moves"`
	Reports       []report          `json:"reports,omitempty"`
	Lines         []*line           `json:"lines"`
	Dropped       []dropped         `json:"dropped,omitempty"`
	HoldUntil     time.Time         `json:"hold_until,omitzero"`
	Stranded      time.Time         `json:"stranded_since,omitzero"`
	AskedRoutes   time.Time         `json:"asked_routes,omitzero"`
	CapTold       time.Time         `json:"cap_told,omitzero"`
	ShadowCapTold time.Time         `json:"shadow_cap_told,omitzero"`
}

func newLedger() *ledger { return &ledger{Entries: map[string]*entry{}} }

func loadLedger(dir string) (*ledger, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ledgerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return newLedger(), errNoLedger
	}
	if err != nil {
		return nil, err
	}
	l := &ledger{}
	if err := json.Unmarshal(raw, l); err != nil || l.Entries == nil {
		return newLedger(), errBadLedger
	}
	for _, e := range l.Entries {
		if e == nil {
			return newLedger(), errBadLedger
		}
	}
	return l, nil
}

func setAsideLedger(dir string, now time.Time) error {
	from := filepath.Join(dir, ledgerFile)
	return os.Rename(from, from+".corrupt-"+now.UTC().Format("20060102T150405Z"))
}

func (l *ledger) forgetOld(now time.Time) {
	for k, e := range l.Entries {
		if now.Sub(e.At) > forgetPast {
			delete(l.Entries, k)
		}
	}
	l.Dropped = slices.DeleteFunc(l.Dropped, func(d dropped) bool { return now.Sub(d.At) > showDropped })
}

func (l *ledger) movesWithin(now time.Time, window time.Duration) int {
	kept := l.Moves[:0]
	for _, at := range l.Moves {
		if at.After(now) {
			at = now
		}
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	l.Moves = kept
	return len(kept)
}

func (l *ledger) shadowMovesWithin(now time.Time, window time.Duration) int {
	n := 0
	for _, e := range l.Entries {
		if e.Shadow && e.Step == stepMoved && now.Sub(e.At) < window {
			n++
		}
	}
	return n
}

func (l *ledger) open(aria string, shadow bool, steps ...step) *entry {
	var newest *entry
	for _, e := range l.Entries {
		if e.Aria == aria && e.Shadow == shadow && slices.Contains(steps, e.Step) && (newest == nil || e.Failed.After(newest.Failed)) {
			newest = e
		}
	}
	return newest
}

func (l *ledger) cameFrom(aria, route string) bool {
	for _, e := range l.Entries {
		if e.Aria == aria && !e.Shadow && e.To != "" && e.From == route && (e.Step == stepMoved || e.Step == stepClosed) {
			return true
		}
	}
	return false
}

func (l *ledger) waits(key string) bool {
	return slices.ContainsFunc(l.Lines, func(o *line) bool { return o.Key == key })
}

func (l *ledger) close(aria string, now time.Time) {
	for _, e := range l.Entries {
		if e.Aria == aria && slices.Contains([]step{stepSeen, stepAsked, stepMoving, stepStranded}, e.Step) {
			e.Step, e.At, e.To = stepClosed, now, ""
		}
	}
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if held, err := os.ReadFile(path); err == nil && bytes.Equal(held, raw) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, fmt.Errorf("state lock: %w", err)
	}
	return func() { f.Close() }, nil
}

func pausedSince(dir string) (time.Time, string, bool) {
	path := filepath.Join(dir, pausedFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, "", false
	}
	if err != nil {
		return time.Time{}, "unreadable", true
	}
	why, _ := os.ReadFile(path)
	return info.ModTime(), string(why), true
}
