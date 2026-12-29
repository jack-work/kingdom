package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	rosterSource   = "roster"
	providerSource = "provider"
	manifestSource = "manifest"
)

type fleetReader interface {
	Forms(ctx context.Context) ([]byte, error)
	Arias(ctx context.Context) ([]byte, error)
	Provider(ctx context.Context) ([]byte, error)
	Form(ctx context.Context, id string) ([]byte, error)
	Version(ctx context.Context, id string) (uint64, error)
	Log(ctx context.Context, id, path string) ([]byte, error)
}

type readCLI struct{ cli }

func (c readCLI) Forms(ctx context.Context) ([]byte, error) {
	return c.call(ctx, "form ls", "form", "ls", "-j")
}

func (c readCLI) Arias(ctx context.Context) ([]byte, error) {
	return c.call(ctx, "list", "list", "-j")
}

func (c readCLI) Provider(ctx context.Context) ([]byte, error) {
	return c.call(ctx, "doctor provider", "doctor", "provider", "-j", "-c", "200")
}

func (c readCLI) Form(ctx context.Context, id string) ([]byte, error) {
	return c.cli.Read(ctx, id)
}

func (c readCLI) Version(ctx context.Context, id string) (uint64, error) {
	raw, err := c.call(ctx, "form show --version", "form", "show", "--id", id, "--version", "-j")
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
}

func (c readCLI) Log(ctx context.Context, id, path string) ([]byte, error) {
	return c.call(ctx, "form log", "form", "log", id, "-k", path, "-n", "1000", "-j")
}

const consistentReads = 3

func readQueue(ctx context.Context, fr fleetReader, id string) (map[string]json.RawMessage, bool) {
	for range consistentReads {
		before, err := fr.Version(ctx, id)
		if err != nil {
			return nil, false
		}
		var top map[string]json.RawMessage
		var queue map[string]json.RawMessage
		if !decoded(&top)(fr.Form(ctx, id)) {
			return nil, false
		}
		queued, err := entriesOf(top)
		if err != nil || json.Unmarshal(queued, &queue) != nil || queue == nil {
			return nil, false
		}
		after, err := fr.Version(ctx, id)
		if err != nil {
			return nil, false
		}
		if after == before {
			return queue, true
		}
	}
	return nil, false
}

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
type sample struct {
	Aria, Method string
	At           int64 `json:"started_at_ms"`
	Busy         bool  `json:"in_flight"`
	Status       int
	Stream       struct{ Status string }
}

type finding struct{ Queue, Entry, Condition string }

func (f finding) key() string { return f.Queue + "/" + f.Entry + "/" + f.Condition }

type summary struct {
	At       time.Time           `json:"at"`
	Missing  []string            `json:"unknown_sources"`
	Seats    int                 `json:"seats"`
	Routes   map[string]int      `json:"configured_routes"`
	Issues   map[string][]string `json:"issues"`
	Open     map[string]int      `json:"open"`
	Traffic  map[string]int      `json:"recent_seat_requests"`
	findings []finding
	known    map[string]bool
	reads    map[string]queueRead
	tallies  map[string]int
	listed   map[string]bool
}

func newSummary(now time.Time) summary {
	return summary{At: now.UTC(), Missing: []string{}, Routes: map[string]int{}, Issues: map[string][]string{}, Open: map[string]int{}, Traffic: map[string]int{}, known: map[string]bool{}, reads: map[string]queueRead{}, tallies: map[string]int{}}
}

func (r *summary) issue(condition, queue, entry string) {
	subject := entry
	if queue != rosterSource {
		subject = queue + "/" + entry
	}
	r.Issues[condition] = append(r.Issues[condition], subject)
	r.findings = append(r.findings, finding{queue, entry, condition})
}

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
			r.issue("unavailable", rosterSource, s.Name)
			continue
		}
		ids[h.ID] = true
		if h.Provider == "" || h.Model == "" {
			r.issue("no_route", rosterSource, s.Name)
		} else {
			r.Routes[h.Provider+"/"+h.Model]++
		}
		if h.Expires != nil && *h.Expires > 0 && *h.Expires <= r.At.Add(24*time.Hour).UnixMilli() {
			r.issue("expiry", rosterSource, s.Name)
		}
		if h.Limit > 0 && h.Context >= h.Limit/2 {
			r.issue("handoff", rosterSource, s.Name)
		}
	}
	return ids
}

func decodeTicket(raw json.RawMessage) (state string, owner json.RawMessage, ok bool) {
	var e map[string]json.RawMessage
	if json.Unmarshal(raw, &e) != nil || e == nil {
		return "", nil, false
	}
	if s, has := e["state"]; has && string(s) != "null" && json.Unmarshal(s, &state) != nil {
		return "", nil, false
	}
	if o := e["claimed_by"]; len(o) > 0 && string(o) != "null" {
		owner = o
	}
	return state, owner, true
}

type lease int

const (
	leaseMalformed lease = iota
	leaseAbsent
	leaseHeld
)

func leaseUntil(raw json.RawMessage) (time.Time, lease) {
	var c map[string]json.RawMessage
	if json.Unmarshal(raw, &c) != nil || c == nil {
		return time.Time{}, leaseMalformed
	}
	text := map[string]string{}
	for _, k := range []string{"role", "aria", "at", "lease_until"} {
		v, has := c[k]
		if !has || string(v) == "null" {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return time.Time{}, leaseMalformed
		}
		text[k] = s
	}
	until, has := text["lease_until"]
	if !has {
		return time.Time{}, leaseAbsent
	}
	at, err := time.Parse(time.RFC3339, until)
	if err != nil {
		return time.Time{}, leaseMalformed
	}
	return at, leaseHeld
}

func (r *summary) leases(name string, q map[string]json.RawMessage) {
	r.Open[name] = 0
	for id, raw := range q {
		state, owner, ok := decodeTicket(raw)
		if !ok {
			r.Open[name]++
			r.issue("malformed_entry", name, id)
			continue
		}
		if slices.Contains(finished, state) {
			continue
		}
		r.Open[name]++
		if state == "" {
			r.issue("no_state", name, id)
		}
		if owner == nil {
			if state == "claimed" {
				r.issue("no_lease", name, id)
			}
			continue
		}
		switch until, held := leaseUntil(owner); {
		case held == leaseMalformed:
			r.issue("malformed_claim", name, id)
		case held == leaseAbsent:
			r.issue("no_lease", name, id)
		case !until.After(r.At):
			r.issue("expired_lease", name, id)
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

func decoded(dest any) func([]byte, error) bool {
	return func(raw []byte, err error) bool { return err == nil && json.Unmarshal(raw, dest) == nil }
}

func observe(ctx context.Context, fr fleetReader, m manifest, problems int, now time.Time) summary {
	r := newSummary(now)
	var forms []binding
	var people []holder
	r.known[rosterSource], r.known[providerSource] = false, false
	formsRead := decoded(&forms)(fr.Forms(ctx))
	if formsRead {
		r.listed = map[string]bool{}
		for _, f := range forms {
			r.listed[f.ID] = true
		}
	}
	if !formsRead || len(forms) == 0 || !decoded(&people)(fr.Arias(ctx)) || len(people) == 0 {
		r.Missing = append(r.Missing, rosterSource)
	} else {
		ids := r.roster(m.Roles, forms, people)
		if r.Seats == 0 {
			r.Missing = append(r.Missing, "seats")
		} else {
			r.known[rosterSource] = true
		}
		var recent struct{ Rounds []sample }
		if !decoded(&recent)(fr.Provider(ctx)) || recent.Rounds == nil {
			r.Missing = append(r.Missing, providerSource)
		} else {
			r.known[providerSource] = true
			r.traffic(ids, recent.Rounds)
		}
	}
	r.known[manifestSource] = problems == 0
	if problems != 0 {
		r.Missing = append(r.Missing, manifestSource)
	}
	for _, q := range m.Queues {
		r.known[q.Name] = false
		var entries map[string]json.RawMessage
		ok := false
		if !q.lost {
			entries, ok = readQueue(ctx, fr, q.Form)
		}
		if !ok {
			r.Missing = append(r.Missing, q.Name)
			continue
		}
		r.known[q.Name] = true
		r.reads[q.Name] = queueRead{form: q.Form, entries: entries}
		r.leases(q.Name, entries)
	}
	for _, v := range r.Issues {
		slices.Sort(v)
	}
	return r
}

func audit(ctx context.Context, fr fleetReader, m manifest, problems int, now time.Time, out io.Writer) int {
	r := observe(ctx, fr, m, problems, now)
	if json.NewEncoder(out).Encode(r) != nil || len(r.Missing) > 0 {
		return exitFault
	}
	return exitClean
}
