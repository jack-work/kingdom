package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"time"
)

type seat struct {
	Name, Form string
	Managed    []string
}
type binding struct {
	ID     string
	Target string `json:"target_aria"`
}
type holder struct {
	ID, Provider, Model string
	Retired             *int64 `json:"retired_at"`
	Reaped              *int64 `json:"reaped_at"`
	Expires             *int64 `json:"expires_at"`
	Context             int64  `json:"context_tokens"`
	Limit               int64  `json:"context_limit"`
}
type claim struct {
	Until string `json:"lease_until"`
}
type ticket struct {
	State string
	Owner *claim `json:"claimed_by"`
}
type sample struct {
	Aria, Method string
	At           int64 `json:"started_at_ms"`
	Busy         bool  `json:"in_flight"`
	Status       int
	Stream       struct{ Status string }
}
type summary struct {
	At      time.Time           `json:"at"`
	Missing []string            `json:"unknown_sources"`
	Seats   int                 `json:"seats"`
	Routes  map[string]int      `json:"configured_routes"`
	Issues  map[string][]string `json:"issues"`
	Open    map[string]int      `json:"open"`
	Traffic map[string]int      `json:"recent_seat_requests"`
}

func (r *summary) issue(key, subject string) { r.Issues[key] = append(r.Issues[key], subject) }
func (r *summary) roster(roles []seat, forms []binding, holders []holder) map[string]bool {
	targets := map[string]string{}
	for _, f := range forms {
		targets[f.ID] = f.Target
	}
	live := map[string]holder{}
	for _, h := range holders {
		live[h.ID] = h
	}
	ids := map[string]bool{}
	for _, s := range roles {
		if !slices.Contains(s.Managed, "chartered.seat") {
			continue
		}
		r.Seats++
		h, ok := live[targets[s.Form]]
		if !ok || h.ID == "" || h.Retired != nil || h.Reaped != nil {
			r.issue("unavailable", s.Name)
			continue
		}
		ids[h.ID] = true
		if h.Provider == "" || h.Model == "" {
			r.issue("no_route", s.Name)
		} else {
			r.Routes[h.Provider+"/"+h.Model]++
		}
		if h.Expires != nil && *h.Expires > 0 && *h.Expires <= r.At.Add(24*time.Hour).UnixMilli() {
			r.issue("expiry", s.Name)
		}
		if h.Limit > 0 && h.Context >= h.Limit/2 {
			r.issue("handoff", s.Name)
		}
	}
	return ids
}
func (r *summary) leases(name string, q map[string]ticket) {
	r.Open[name] = 0
	for id, t := range q {
		if slices.Contains(finished, t.State) {
			continue
		}
		r.Open[name]++
		key := name + "/" + id
		if t.State == "" {
			r.issue("no_state", key)
		}
		if t.Owner == nil && t.State != "claimed" {
			continue
		}
		if t.Owner == nil || t.Owner.Until == "" {
			r.issue("no_lease", key)
			continue
		}
		until, err := time.Parse(time.RFC3339, t.Owner.Until)
		if err != nil {
			r.issue("invalid_lease", key)
		} else if !until.After(r.At) {
			r.issue("expired_lease", key)
		}
	}
}
func (r *summary) traffic(ids map[string]bool, rounds []sample) {
	for _, s := range rounds {
		if !ids[s.Aria] || s.Busy || s.Method == "GET" || s.At < r.At.Add(-15*time.Minute).UnixMilli() || s.At > r.At.UnixMilli() {
			continue
		}
		switch {
		case s.Status >= 400:
			r.Traffic["http_error"]++
		case s.Stream.Status == "completed":
			r.Traffic["completed"]++
		default:
			r.Traffic["inconclusive"]++
		}
	}
}
func audit(m manifest, problems int, out io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	c := cli{bin: m.Figaro}
	if c.bin == "" {
		c.bin = "figaro"
	}
	r := summary{At: time.Now().UTC(), Missing: []string{}, Routes: map[string]int{}, Issues: map[string][]string{}, Open: map[string]int{}, Traffic: map[string]int{}}
	read := func(dest any, args ...string) bool {
		raw, err := c.call(ctx, "health", args...)
		return err == nil && json.Unmarshal(raw, dest) == nil
	}
	var forms []binding
	var people []holder
	if !read(&forms, "form", "ls", "-j") || len(forms) == 0 || !read(&people, "list", "-j") || len(people) == 0 {
		r.Missing = append(r.Missing, "roster")
	} else {
		ids := r.roster(m.Roles, forms, people)
		if r.Seats == 0 {
			r.Missing = append(r.Missing, "seats")
		}
		var recent struct{ Rounds []sample }
		if !read(&recent, "doctor", "provider", "-j", "-c", "200") || recent.Rounds == nil {
			r.Missing = append(r.Missing, "provider")
		} else {
			r.traffic(ids, recent.Rounds)
		}
	}
	if problems != 0 {
		r.Missing = append(r.Missing, "manifest")
	}
	for _, q := range m.Queues {
		var f struct{ Queue map[string]ticket }
		if !read(&f, "form", "show", "--id", q.Form, "-j") || f.Queue == nil {
			r.Missing = append(r.Missing, q.Name)
			continue
		}
		r.leases(q.Name, f.Queue)
	}
	for _, v := range r.Issues {
		slices.Sort(v)
	}
	if json.NewEncoder(out).Encode(r) != nil || len(r.Missing) > 0 {
		return exitFault
	}
	return exitClean
}
