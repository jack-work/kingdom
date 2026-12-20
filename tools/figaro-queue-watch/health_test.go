package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestReadOnlyHealth(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"expiry without a queue mutation", `{"q":{"work":{"state":"claimed","claimed_by":{"lease_until":"2026-01-01T01:00:00+01:00"}},"past":{"state":"done","claimed_by":{"lease_until":"2025-01-01T00:00:00Z"}},"pending":{"state":"posted"}}}`, `{"expired_lease":["demo/work"]}`},
		{"bad lease is not a missed deadline", `{"q":{"x":{"state":"claimed","claimed_by":{"lease_until":"bad"}},"y":{"state":"claimed"}}}`, `{"invalid_lease":["demo/x"],"no_lease":["demo/y"]}`},
		{"unfilled seat", `{"roles":[{"name":"pilot","form":"@a","managed":["chartered.seat"]},{"name":"other","managed":["chartered.kind"]}]}`, `{"unavailable":["pilot"]}`},
		{"recent traffic only for current holder", `{"roles":[{"name":"pilot","form":"@a","managed":["chartered.seat"]}],"bindings":[{"id":"@a","target_aria":"abc"}],"people":[{"id":"abc","provider":"p","model":"m"}],"rounds":[{"aria":"abc","started_at_ms":1767225599000,"status":503},{"aria":"abc","started_at_ms":1767225599000,"status":200},{"aria":"abc","started_at_ms":1767225599000,"stream":{"status":"completed"}},{"aria":"old","started_at_ms":1767225599000,"status":503},{"aria":"abc","started_at_ms":1,"status":503}]}`, `{"http_error":1,"inconclusive":1,"completed":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f struct {
				Q        map[string]ticket
				Roles    []seat
				Bindings []binding
				People   []holder
				Rounds   []sample
			}
			if err := json.Unmarshal([]byte(tc.input), &f); err != nil {
				t.Fatal(err)
			}
			r := summary{At: time.Unix(1767225600, 0), Issues: map[string][]string{}, Routes: map[string]int{}, Traffic: map[string]int{}, Open: map[string]int{}}
			r.leases("demo", f.Q)
			r.traffic(r.roster(f.Roles, f.Bindings, f.People), f.Rounds)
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
	if audit(manifest{Figaro: "/nonexistent/figaro", Queues: []queue{{Name: "demo", Form: "@00000001"}}}, 0, &out) != exitFault || !bytes.Contains(out.Bytes(), []byte(`"unknown_sources":["roster","demo"]`)) {
		t.Fatal(out.String())
	}
}
