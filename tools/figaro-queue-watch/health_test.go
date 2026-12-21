package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestReadOnlyHealth(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"expiry without a queue mutation", `{"q":{"work":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a1","lease_until":"2026-01-01T01:00:00+01:00"}},"past":{"state":"done","claimed_by":{"lease_until":"2025-01-01T00:00:00Z"}},"pending":{"state":"posted"}}}`, `{"expired_lease":["demo/work"]}`},
		{"bad lease is a malformed claim, not a missed deadline", `{"q":{"x":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a1","lease_until":"bad"}},"y":{"state":"claimed"}}}`, `{"malformed_claim":["demo/x"],"no_lease":["demo/y"]}`},
		{"one string claim poisons only its entry", `{"q":{"bad":{"state":"claimed","claimed_by":"Pilot"},"late":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a1","lease_until":"2025-06-01T00:00:00Z"}},"fine":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a2","lease_until":"2027-01-01T00:00:00Z"}}}}`, `{"malformed_claim":["demo/bad"],"expired_lease":["demo/late"]}`},
		{"a claim missing role, aria or lease is malformed", `{"q":{"r":{"state":"claimed","claimed_by":{"aria":"a1","lease_until":"2027-01-01T00:00:00Z"}},"a":{"state":"claimed","claimed_by":{"role":"Pilot","lease_until":"2027-01-01T00:00:00Z"}},"l":{"state":"claimed","claimed_by":{"role":"Pilot","aria":"a1"}},"n":{"state":"claimed","claimed_by":["Pilot"]}}}`, `{"malformed_claim":["demo/a","demo/l","demo/n","demo/r"]}`},
		{"an entry that is not an object, or whose state is not a string, stands alone", `{"q":{"s":"posted","t":{"state":7},"ok":{"state":"posted"}}}`, `{"malformed_entry":["demo/s","demo/t"]}`},
		{"unfilled seat", `{"roles":[{"name":"pilot","form":"@a","managed":["chartered.seat"]},{"name":"other","managed":["chartered.kind"]}]}`, `{"unavailable":["pilot"]}`},
		{"recent traffic only for current holder", `{"roles":[{"name":"pilot","form":"@a","managed":["chartered.seat"]}],"bindings":[{"id":"@a","target_aria":"abc"}],"people":[{"id":"abc","provider":"p","model":"m"}],"rounds":[{"aria":"abc","started_at_ms":1767225599000,"status":503},{"aria":"abc","started_at_ms":1767225599000,"status":200},{"aria":"abc","started_at_ms":1767225599000,"stream":{"status":"completed"}},{"aria":"old","started_at_ms":1767225599000,"status":503},{"aria":"abc","started_at_ms":1,"status":503}]}`, `{"http_error":1,"inconclusive":1,"completed":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f struct {
				Q        map[string]json.RawMessage
				Roles    []seat
				Bindings []binding
				People   []holder
				Rounds   []sample
			}
			if err := json.Unmarshal([]byte(tc.input), &f); err != nil {
				t.Fatal(err)
			}
			r := newSummary(time.Unix(1767225600, 0))
			r.leases("demo", f.Q)
			r.traffic(r.roster(f.Roles, f.Bindings, f.People), f.Rounds)
			for _, v := range r.Issues {
				slices.Sort(v)
			}
			var got any = r.Issues
			if f.Rounds != nil {
				got = r.Traffic
			}
			b, _ := json.Marshal(got)
			var actual, want any
			if json.Unmarshal(b, &actual) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(actual, want) {
				t.Fatalf("got %s, want %s", b, tc.want)
			}
		})
	}
}
func TestDaemonOffline(t *testing.T) {
	var out bytes.Buffer
	m := manifest{Queues: []queue{{Name: "demo", Form: "@00000001"}}}
	if audit(context.Background(), readCLI{cli{bin: "/nonexistent/figaro"}}, m, 0, time.Now(), &out) != exitFault || !bytes.Contains(out.Bytes(), []byte(`"unknown_sources":["roster","demo"]`)) {
		t.Fatal(out.String())
	}
}
