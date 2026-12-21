package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type authorityStep struct {
	Role  string `json:"role"`
	Stage string `json:"stage"`
	Owner string `json:"owner"`
	Aria  string `json:"aria"`
	designation
}

type designationFields struct {
	Target   string `json:"target"`
	Executor string `json:"executor"`
	Verifier string `json:"verifier"`
}

func (s *authorityStep) UnmarshalJSON(raw []byte) error {
	var plain struct {
		Role  string `json:"role"`
		Stage string `json:"stage"`
		Owner string `json:"owner"`
		Aria  string `json:"aria"`
		designationFields
	}
	if err := json.Unmarshal(raw, &plain); err != nil {
		return err
	}
	*s = authorityStep{Role: plain.Role, Stage: plain.Stage, Owner: plain.Owner, Aria: plain.Aria, designation: designation(plain.designationFields)}
	return nil
}

type authorityFixture struct {
	Seats json.RawMessage `json:"seats"`
	Rows  []struct {
		Name       string          `json:"name"`
		EntryOwner string          `json:"entry_owner"`
		OwnerLog   []string        `json:"owner_log"`
		Queue      string          `json:"queue"`
		Kind       string          `json:"kind"`
		Target     bool            `json:"target"`
		History    []authorityStep `json:"history"`
		Write      authorityStep   `json:"write"`
		Want       string          `json:"want"`
	} `json:"rows"`
}

func authorityRecords(steps []authorityStep) []map[string]any {
	var out []map[string]any
	for i, s := range steps {
		kind := "move"
		if i > 0 && steps[i-1].Stage == s.Stage {
			kind = "renew"
		}
		rec := map[string]any{
			"v": 1, "rev": i + 1, "event": fmt.Sprintf("ev-%d", i+1), "type": kind, "stage": s.Stage, "attempt": 1,
			"by": map[string]string{"role": s.Role, "aria": s.Aria}, "owner": s.Owner,
			"at": fmt.Sprintf("2026-12-20T19:%02d:00Z", i+1), "due": fmt.Sprintf("2026-12-21T%02d:00:00Z", i+1), "evidence": []string{},
		}
		if !s.designation.empty() {
			rec["target"], rec["executor_role"], rec["verifier_role"] = s.Target, s.Executor, s.Verifier
		}
		out = append(out, rec)
	}
	return out
}

func TestReceiptAuthorityRows(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f authorityFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "role-seats.json")
	if err := os.WriteFile(path, f.Seats, 0o600); err != nil {
		t.Fatal(err)
	}
	seats, err := loadRoleSeats(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range f.Rows {
		t.Run(row.Name, func(t *testing.T) {
			recs := authorityRecords(append(slices.Clone(row.History), row.Write))
			history := map[string]any{}
			for _, r := range recs {
				history[fmt.Sprintf("r%d", r["rev"])] = r
			}
			e := map[string]json.RawMessage{}
			for k, v := range map[string]any{"state": "posted", "owner": row.EntryOwner, "receipts": history, "receipt": recs[len(recs)-1]} {
				e[k], _ = json.Marshal(v)
			}
			if row.Kind != "" {
				e["kind"], _ = json.Marshal(row.Kind)
			}
			if row.Target {
				e["target"], _ = json.Marshal("spain-switch")
			}
			owners := row.OwnerLog
			if owners == nil {
				owners = []string{row.EntryOwner}
			}
			j := &receiptJudge{read: ownerLogReader{"order": ownerLogLines("order", owners)}, budget: logReadsPerTick, seats: seats, now: time.Date(2026, 12, 20, 19, 30, 0, 0, time.UTC)}
			mem := receiptMemory{Digests: map[string]string{}, Writers: map[string]string{}}
			var got []string
			for _, c := range j.entry(context.Background(), cmp.Or(row.Queue, "@000000b1"), "order", e, &mem) {
				if slices.Contains(classJudged, c) {
					got = append(got, c)
				}
			}
			want := strings.Split(row.Want, ",")
			if row.Want == "ok" {
				want = nil
			}
			if !slices.Equal(got, want) {
				t.Fatalf("conditions %v, want %v", got, want)
			}
		})
	}
}

type ownerLogReader map[string][]byte

func (r ownerLogReader) Log(_ context.Context, _, path string) ([]byte, error) {
	for entry, log := range r {
		if path == ownerKey(entry) {
			return log, nil
		}
	}
	return nil, errors.New("figaro: form log: not in the fixture")
}

func (ownerLogReader) Forms(context.Context) ([]byte, error)    { return nil, errors.ErrUnsupported }
func (ownerLogReader) Arias(context.Context) ([]byte, error)    { return nil, errors.ErrUnsupported }
func (ownerLogReader) Provider(context.Context) ([]byte, error) { return nil, errors.ErrUnsupported }
func (ownerLogReader) Form(context.Context, string) ([]byte, error) {
	return nil, errors.ErrUnsupported
}
func (ownerLogReader) Version(context.Context, string) (uint64, error) {
	return 0, errors.ErrUnsupported
}
