package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

func (s *authorityStep) UnmarshalJSON(raw []byte) error {
	var plain struct {
		Role     string `json:"role"`
		Stage    string `json:"stage"`
		Owner    string `json:"owner"`
		Aria     string `json:"aria"`
		Target   string `json:"target"`
		Executor string `json:"executor"`
		Verifier string `json:"verifier"`
	}
	if err := json.Unmarshal(raw, &plain); err != nil {
		return err
	}
	*s = authorityStep{Role: plain.Role, Stage: plain.Stage, Owner: plain.Owner, Aria: plain.Aria, designation: designation{plain.Target, plain.Executor, plain.Verifier}}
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
	now := time.Date(2026, 12, 20, 19, 30, 0, 0, time.UTC)
	pol := policy{writes: true, movesTo: stageOwners, next: handOffs}
	for _, row := range f.Rows {
		t.Run(row.Name, func(t *testing.T) {
			var recs []record
			for i, s := range row.History {
				kind := typeMove
				if i > 0 && row.History[i-1].Stage == s.Stage {
					kind = typeRenew
				}
				due := fmt.Sprintf("2026-12-21T%02d:00:00Z", i+1)
				recs = append(recs, record{V: recordV, Rev: i + 1, Event: fmt.Sprintf("ev-%d", i+1), Type: kind, Stage: s.Stage, Attempt: 1,
					By: writer{Role: s.Role, Aria: s.Aria}, Owner: s.Owner, designation: s.designation, At: fmt.Sprintf("2026-12-20T19:%02d:00Z", i+1), Due: &due, Evidence: []string{}})
			}
			due := time.Date(2026, 12, 21, len(recs)+1, 0, 0, 0, time.UTC)
			req := request{form: cmp.Or(row.Queue, "@000000b1"), entry: "order", stage: row.Write.Stage, event: "ev-new", owner: row.Write.Owner,
				by: writer{Role: row.Write.Role, Aria: row.Write.Aria}, designation: row.Write.designation, due: &due,
				evidence: []string{"2026/12/20/x-row.md"}}
			owners := row.OwnerLog
			if owners == nil {
				owners = []string{row.EntryOwner}
			}
			history, err := ownerHistoryOf(ownerLogLines("order", owners), "order")
			if err != nil {
				t.Fatal(err)
			}
			_, err = decide(pol, seats, order{owner: row.EntryOwner, kind: row.Kind, targeted: row.Target, history: history}, req, recs, now)
			if (err == nil) != (row.Want == "ok") {
				t.Fatalf("decide: %v, want %s", err, row.Want)
			}
		})
	}
}
