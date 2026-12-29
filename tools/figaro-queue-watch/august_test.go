package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	millIndex = "@90000005000000000000000000000000"
	wheel     = "@90000006000000000000000000000000"
)

func indexForm(issues string) string {
	return `{"name": "august index Mill Lead", "august_index": {"spec": 1, "owner": {"form": "` + lead + `", "name": "Mill Lead"}, "issues": {` + issues + `}}}`
}

const (
	wheelNew      = `"00000000000a": {"form": "` + wheel + `", "title": "The wheel stops", "type": "WORK", "state": "NEW", "priority": "NOW", "asked_at": "2026-01-05T08:00:00Z", "children": ["` + wheel + `#00000000000b"]`
	question      = `"00000000000b": {"form": "` + wheel + `", "title": "Which gate?", "type": "QUESTION", "state": "NEW", "priority": "NOW", "blocks": true, "answerer": "miller"`
	claimedSoon   = `"00000000000c": {"form": "` + handoff + `", "title": "Oil the axle", "type": "WORK", "state": "CLAIMED", "priority": "NEXT", "holder": {"role": {"form": "` + lead + `", "name": "Mill Lead"}, "figaro": "a1"}, "until": "2026-01-05T12:00:00Z"`
	claimedLonger = `"00000000000c": {"form": "` + handoff + `", "title": "Oil the axle", "type": "WORK", "state": "CLAIMED", "priority": "NEXT", "holder": {"role": {"form": "` + lead + `", "name": "Mill Lead"}, "figaro": "a1"}, "until": "2026-01-06T12:00:00Z"`
)

func TestAnIndexIsWatchedAsAQueue(t *testing.T) {
	r := newRig(t)
	q := queue{Name: "august-mill-lead", Form: millIndex, Owner: lead}
	at := func(issues ...string) []sent {
		t.Helper()
		r.fig.set(millIndex, indexForm(strings.Join(issues, "}, ")+"}"))
		return r.tick(q)
	}
	if got := at(wheelNew, question, claimedSoon); len(got) != 0 {
		t.Fatalf("the first tick told %v", got)
	}
	said := func(rest string) string { return "Queue august-mill-lead (" + millIndex + ") changed: " + rest }
	for _, step := range []struct {
		name   string
		issues []string
		want   string
	}{
		{"nothing", []string{wheelNew, question, claimedSoon}, ""},
		{"a claim is kept", []string{wheelNew, question, claimedLonger}, ""},
		{"a comment", []string{wheelNew + `, "comments": 1`, question, claimedLonger}, said(wheel + `#00000000000a "The wheel stops" (blocked).`)},
		{"the answer frees what waited", []string{wheelNew + `, "comments": 1`, strings.Replace(question, `"NEW"`, `"CLOSED"`, 1), claimedLonger}, said(wheel + `#00000000000a "The wheel stops" (new).`)},
		{"the claim is given up", []string{wheelNew + `, "comments": 1`, `"00000000000c": {"form": "` + handoff + `", "title": "Oil the axle", "type": "WORK", "state": "NEW", "priority": "NEXT"`}, said(handoff + `#00000000000c "Oil the axle" (new).`)},
	} {
		got := at(step.issues...)
		if step.want == "" && len(got) != 0 || step.want != "" && (len(got) != 1 || got[0] != sent{lead, step.want}) {
			t.Errorf("%s: told %v, want %q", step.name, got, step.want)
		}
	}
	if r.logs.Len() != 0 {
		t.Errorf("logged %s", r.logs)
	}
}

func TestTheIndexesOfTheRolesAreFollowed(t *testing.T) {
	seats := []string{"chartered.seat"}
	m := manifest{
		Roles: []seat{
			{Name: "mill-lead", Form: lead, Managed: seats}, {Name: "mill-knight", Form: knight, Managed: seats},
			{Name: "mill-reader", Form: wheel, Managed: seats}, {Name: "form-mill", Form: handoff},
		},
		Queues: []queue{handoffQueue(knight)},
	}
	forms := map[string]string{lead: `{"august-index": "` + millIndex + `"}`, knight: `{"name": "Mill Knight"}`}
	problems := followIndexes(context.Background(), &m, func(_ context.Context, form string) ([]byte, error) {
		if forms[form] == "" {
			return nil, errors.New("daemon down")
		}
		return []byte(forms[form]), nil
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "mill-reader") {
		t.Errorf("problems %q, want the one role that did not read", problems)
	}
	var names []string
	for _, q := range m.Queues {
		names = append(names, q.Name)
	}
	if !slices.Equal(names, []string{"backend-handoff", "august-mill-lead", "august-mill-reader"}) {
		t.Fatalf("queues %v", names)
	}
	if got := m.Queues[1]; got.Form != millIndex || !slices.Equal(got.targets(), []string{lead, knight}) || got.lost {
		t.Errorf("the index of the lead: %+v, want its owner and who studied its old queue", got)
	}
	if !m.Queues[2].lost {
		t.Error("an index that was not found out is not marked")
	}
}

type indexReader struct {
	fleetReader
	body string
}

func (indexReader) Version(context.Context, string) (uint64, error) { return 7, nil }
func (r indexReader) Form(context.Context, string) ([]byte, error)  { return []byte(r.body), nil }

func TestTheClockJudgesTheClaimsOfAnIndex(t *testing.T) {
	r := newSummary(time.Date(2026, 1, 5, 13, 0, 0, 0, time.UTC))
	for name, body := range map[string]string{
		"late": indexForm(wheelNew + "}, " + claimedSoon + "}"), "kept": indexForm(claimedLonger + "}"), "read": indexForm(strings.Replace(claimedSoon, "CLAIMED", "REVIEW", 1) + "}"), "empty": indexForm(""),
		"odd": indexForm(`"00000000000d": {"title": 7}`),
	} {
		entries, ok := readQueue(context.Background(), indexReader{body: body}, millIndex)
		if !ok {
			t.Fatalf("%s does not read", name)
		}
		r.leases(name, entries)
	}
	got, _ := json.Marshal(r.Issues)
	if want := `{"expired_lease":["late/` + handoff + `#00000000000c"],"malformed_entry":["odd/00000000000d"]}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if r.Open["late"] != 2 || r.Open["kept"] != 1 || r.Open["read"] != 1 || r.Open["empty"] != 0 {
		t.Errorf("open %v", r.Open)
	}
	if _, ok := readQueue(context.Background(), indexReader{body: `{"august_index": 7}`}, millIndex); ok {
		t.Error("an index that is no object reads as an empty queue")
	}
}
