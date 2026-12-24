package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	stageClosed     = "closed"
	writerOK        = "ok"
	writerOther     = "mismatch"
	writerRewrote   = "rewritten"
	writerUnknown   = "unverifiable"
	logReadsPerTick = 32
	roleSeatsV      = 1
	roleSeatsSource = "role-seats"
)

const (
	firstKnown = iota
	firstUnverified
	firstNone
)

var (
	revKey            = regexp.MustCompile(`^r([1-9][0-9]*)$`)
	fullAriaID        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	evidenceStages    = []string{"live", "verified", "stopped", "rolled_back", stageClosed}
	classJudged       = []string{"owner_unknown", "owner_changed", "bad_handoff", "bad_renewal", "bad_designation"}
	deployStages      = []string{"ordered", "running", "live", "verified"}
	enteredDeployment = []string{"authorized", "ordered", "running", "live"}
	handOffs          = map[string][]string{
		"":            {"posted", "claimed"},
		"posted":      {"claimed", stageClosed},
		"claimed":     {"building", "posted", stageClosed},
		"building":    {"review", stageClosed},
		"review":      {"frozen", "building", "verified", stageClosed},
		"frozen":      {"authorized", "building", stageClosed},
		"authorized":  {"ordered", stageClosed},
		"ordered":     {"running", stageClosed},
		"running":     {"live", "stopped", "rolled_back"},
		"live":        {"verified", "stopped", "rolled_back"},
		"verified":    {stageClosed},
		"stopped":     {stageClosed},
		"rolled_back": {stageClosed},
		stageClosed:   nil,
	}
	stageOwners = map[string][]string{
		"lead":       {"posted", "claimed", stageClosed},
		"strategist": {"building", "review", "frozen"},
		"king":       {"authorized"},
		"edge":       {"ordered", "running", "live", "stopped", "rolled_back"},
		"executor":   {"running", "live", "stopped", "rolled_back"},
		"knight":     {"verified"},
		"inspector":  nil,
	}
)

type receiptRecord struct {
	V       int    `json:"v"`
	Rev     int    `json:"rev"`
	Event   string `json:"event"`
	Type    string `json:"type"`
	Stage   string `json:"stage"`
	Attempt int    `json:"attempt"`
	By      struct {
		Role string `json:"role"`
		Aria string `json:"aria"`
	} `json:"by"`
	Owner string `json:"owner"`
	designation
	At       string   `json:"at"`
	Due      *string  `json:"due"`
	Evidence []string `json:"evidence"`
}

func (r receiptRecord) valid() bool {
	_, knownStage := handOffs[r.Stage]
	if r.V != 1 || r.Event == "" || !knownStage || r.Stage == "" || r.Attempt < 1 || r.By.Role == "" || !fullAriaID.MatchString(r.By.Aria) || !exactFormID.MatchString(r.Owner) {
		return false
	}
	if r.Type != "move" && r.Type != "renew" {
		return false
	}
	if _, err := time.Parse(time.RFC3339, r.At); err != nil {
		return false
	}
	if r.Due != nil {
		if _, err := time.Parse(time.RFC3339, *r.Due); err != nil {
			return false
		}
	}
	return !slices.Contains(r.Evidence, "")
}

type designation struct {
	Target   string `json:"target,omitempty"`
	Executor string `json:"executor_role,omitempty"`
	Verifier string `json:"verifier_role,omitempty"`
}

func (d designation) empty() bool { return d == designation{} }

func (s *seating) designationFault(r receiptRecord, authorized *receiptRecord, ordinary bool) bool {
	if r.Stage == "authorized" && r.Type == "move" {
		want, ok := s.targets[r.Target]
		return !ok || r.Target == "" || r.Executor != want.Executor || r.Verifier != want.Verifier || r.Executor == r.By.Role || r.Verifier == r.By.Role
	}
	if authorized == nil {
		return !r.designation.empty() || slices.Contains(deployStages, r.Stage) && !ordinary
	}
	d := authorized.designation
	switch {
	case r.designation != d:
		return true
	case r.Stage == "ordered" && r.Owner != d.Executor, r.Stage == "live" && r.Owner != d.Verifier:
		return true
	case r.Stage == "running" && r.Type == "move" && r.By.Role != d.Executor, r.Stage == "verified" && r.Type == "move" && r.By.Role != d.Verifier:
		return true
	}
	return false
}

type receiptMemory struct {
	Queue        string            `json:"queue"`
	Entry        string            `json:"entry"`
	MaxRev       int               `json:"max_rev"`
	MaxAttempt   int               `json:"max_attempt"`
	Assigned     string            `json:"assigned,omitempty"`
	Reassigned   bool              `json:"reassigned,omitempty"`
	FirstUnknown bool              `json:"first_owner_unverifiable,omitempty"`
	Digests      map[string]string `json:"digests"`
	Writers      map[string]string `json:"writers"`
}

type queueRead struct {
	form    string
	entries map[string]json.RawMessage
}

type receiptJudge struct {
	read    fleetReader
	seats   *seating
	listed  map[string]bool
	now     time.Time
	budget  int
	pending int
}

type seating struct {
	class    map[string]string
	regiment map[string]string
	cross    map[string]bool
	alias    map[string]string
	targets  map[string]designation
	ordinary ordinaryWork
}

type ordinaryWork struct {
	Kinds  []string          `json:"kinds"`
	Queues map[string]string `json:"queues"`
}

func (s *seating) ordinaryQueueRegiment(form string) string {
	if r, ok := s.ordinary.Queues[form]; ok {
		return r
	}
	hit, n := "", 0
	for id, r := range s.ordinary.Queues {
		if len(form) == 9 && strings.HasPrefix(id, form) {
			hit, n = r, n+1
		}
	}
	if n != 1 {
		return ""
	}
	return hit
}

func (s *seating) ordinaryVerifier(form, kind string, targeted, deployed bool, assigned, by string) bool {
	regiment := s.regiment[assigned]
	return regiment != "" && s.ordinaryQueueRegiment(form) == regiment && slices.Contains(s.ordinary.Kinds, kind) &&
		!targeted && !deployed && s.class[by] == "knight" && s.regiment[by] == regiment
}

func loadRoleSeats(path string) (*seating, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("role seats: %w", err)
	}
	var f struct {
		V     int `json:"v"`
		Roles map[string]struct {
			Seat     string `json:"seat"`
			Regiment string `json:"regiment"`
			Name     string `json:"name"`
			Title    string `json:"title"`
		} `json:"roles"`
		Cross    []string     `json:"cross_regiment"`
		Ordinary ordinaryWork `json:"ordinary"`
		Targets  map[string]struct {
			Executor string `json:"executor"`
			Verifier string `json:"verifier"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("role seats %s: %w", path, err)
	}
	if f.V != roleSeatsV || f.Roles == nil {
		return nil, fmt.Errorf("role seats %s: not a v%d role seats file", path, roleSeatsV)
	}
	s := &seating{class: map[string]string{}, regiment: map[string]string{}, cross: map[string]bool{}, alias: map[string]string{}, targets: map[string]designation{}, ordinary: f.Ordinary}
	for name, t := range f.Targets {
		s.targets[name] = designation{Target: name, Executor: t.Executor, Verifier: t.Verifier}
	}
	taken := map[string]bool{}
	for id, r := range f.Roles {
		if !exactFormID.MatchString(id) {
			continue
		}
		s.class[id] = "other"
		if _, ok := stageOwners[r.Seat]; ok {
			s.class[id] = r.Seat
		}
		s.regiment[id] = r.Regiment
		for _, a := range slices.Compact([]string{r.Name, r.Title}) {
			if a == "" {
				continue
			}
			if taken[a] {
				delete(s.alias, a)
				continue
			}
			taken[a] = true
			s.alias[a] = id
		}
	}
	for _, id := range f.Cross {
		s.cross[id] = true
	}
	return s, nil
}

func (s *seating) resolve(owner string) (string, bool) {
	if _, ok := s.class[owner]; ok {
		return owner, true
	}
	id, ok := s.alias[owner]
	return id, ok
}

func (s *seating) sameOwner(a, b string) bool {
	x, okA := s.resolve(a)
	y, okB := s.resolve(b)
	return a == b || okA && okB && x == y
}

func (s *seating) mayOwnNext(assigned, next string) bool {
	if next == assigned || s.cross[next] {
		return true
	}
	r := s.regiment[assigned]
	return r != "" && s.regiment[next] == r
}

func (j *receiptJudge) judge(ctx context.Context, seen *summary, prev map[string]receiptMemory) map[string]receiptMemory {
	next := map[string]receiptMemory{}
	for key, mem := range prev {
		if ok, tracked := seen.known[mem.Queue]; tracked && !ok {
			next[key] = mem
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen.reads)) {
		q := seen.reads[name]
		for _, id := range slices.Sorted(maps.Keys(q.entries)) {
			var e map[string]json.RawMessage
			if json.Unmarshal(q.entries[id], &e) != nil || e == nil {
				continue
			}
			key := name + "/" + id
			_, hasHead := e["receipt"]
			_, hasHistory := e["receipts"]
			if !hasHead && !hasHistory {
				if mem, had := prev[key]; had && mem.MaxRev > 0 {
					next[key] = mem
					seen.issue("rev_regressed", name, id)
				}
				continue
			}
			mem := prev[key]
			mem.Queue, mem.Entry = name, id
			mem.Digests, mem.Writers = cloneOrNew(mem.Digests), cloneOrNew(mem.Writers)
			seen.tallies["receipts.judged"]++
			for _, c := range j.entry(ctx, q.form, id, e, &mem) {
				seen.issue(c, name, id)
			}
			next[key] = mem
		}
	}
	seen.tallies["receipts.unverified"] = j.pending
	return next
}

func (j *receiptJudge) entry(ctx context.Context, form, id string, e map[string]json.RawMessage, mem *receiptMemory) []string {
	var history map[string]json.RawMessage
	if json.Unmarshal(e["receipts"], &history) != nil || len(history) == 0 {
		return []string{"malformed_receipt"}
	}
	recs := map[int]receiptRecord{}
	top := 0
	for k, raw := range history {
		m := revKey.FindStringSubmatch(k)
		var r receiptRecord
		if m == nil || json.Unmarshal(raw, &r) != nil || !r.valid() || strconv.Itoa(r.Rev) != m[1] {
			return []string{"malformed_receipt"}
		}
		recs[r.Rev] = r
		top = max(top, r.Rev)
	}
	var head, last any
	if json.Unmarshal(e["receipt"], &head) != nil || json.Unmarshal(history["r"+strconv.Itoa(top)], &last) != nil || !reflect.DeepEqual(head, last) {
		return []string{"malformed_receipt"}
	}
	found := map[string]bool{}
	if top < mem.MaxRev {
		found["rev_regressed"] = true
	}
	events := map[string]bool{}
	assigned, placed := "", false
	if j.seats != nil {
		var owner string
		json.Unmarshal(e["owner"], &owner)
		first, state := j.firstOwner(ctx, form, id, owner, top > mem.MaxRev, mem)
		switch state {
		case firstNone:
			found["owner_unknown"] = true
		case firstKnown:
			assigned, placed = j.seats.resolve(first)
			if !placed {
				found["owner_unknown"] = true
			}
			if mem.Reassigned || !j.seats.sameOwner(first, owner) {
				mem.Reassigned = true
				found["owner_changed"] = true
			}
		}
	}
	var kind string
	json.Unmarshal(e["kind"], &kind)
	_, targeted := e["target"]
	deployed := false
	var before, authorized *receiptRecord
	for n := 1; n <= top; n++ {
		r, ok := recs[n]
		if !ok {
			found["rev_gap"] = true
			before = nil
			continue
		}
		rn := "r" + strconv.Itoa(n)
		sum := sha256.Sum256(canonical(history[rn]))
		digest := hex.EncodeToString(sum[:16])
		if old := mem.Digests[rn]; old == "" {
			mem.Digests[rn] = digest
		} else if old != digest {
			found["rev_rewritten"] = true
		}
		if events[r.Event] {
			found["event_duplicated"] = true
		}
		events[r.Event] = true
		owns, answers, hands := true, true, true
		if j.seats != nil {
			class, known := j.seats.class[r.By.Role]
			_, nextKnown := j.seats.class[r.Owner]
			if !known || !nextKnown {
				found["owner_unknown"] = true
			}
			owns = !known || slices.Contains(stageOwners[class], r.Stage)
			switch {
			case n == 1:
				answers = !placed || r.By.Role == assigned
			case before != nil:
				answers = r.By.Role == before.Owner
			}
			hands = !placed || !nextKnown || j.seats.mayOwnNext(assigned, r.Owner)
			if authorized != nil && authorized.Attempt != r.Attempt {
				authorized = nil
			}
			ordinary := r.Stage == "verified" && r.Type == "move" && before != nil && before.Stage == "review"
			if j.seats.designationFault(r, authorized, ordinary) {
				found["bad_designation"] = true
			}
			if ordinary && !j.seats.ordinaryVerifier(form, kind, targeted, deployed, assigned, r.By.Role) {
				hands = false
			}
			deployed = deployed || !r.designation.empty() || slices.Contains(enteredDeployment, r.Stage)
			if r.Stage == "authorized" && r.Type == "move" {
				authorized = &r
			}
		}
		if before != nil && r.Attempt < before.Attempt {
			found["stale_attempt"] = true
		}
		from := ""
		if before != nil {
			from = before.Stage
		}
		switch {
		case r.Type == "renew" && (!owns || !answers || before == nil || before.Owner != r.Owner || before.Stage != r.Stage || before.Attempt != r.Attempt || !laterDue(before.Due, r.Due)):
			found["bad_renewal"] = true
		case r.Type == "move" && (!owns || !answers || !hands || !(n > 1 && before == nil) && !slices.Contains(handOffs[from], r.Stage)):
			found["bad_handoff"] = true
		}
		switch j.writer(ctx, form, id, rn, r, mem) {
		case writerOther:
			found["writer_mismatch"] = true
		case writerRewrote:
			found["rev_rewritten"] = true
		}
		before = &r
	}
	now := recs[top]
	if now.Attempt < mem.MaxAttempt {
		found["stale_attempt"] = true
	}
	mem.MaxRev, mem.MaxAttempt = max(mem.MaxRev, top), max(mem.MaxAttempt, now.Attempt)
	if now.Stage != stageClosed {
		if now.Due == nil {
			found["no_due"] = true
		} else if due, _ := time.Parse(time.RFC3339, *now.Due); !j.now.Before(due) {
			found["late"] = true
		}
	}
	var state string
	json.Unmarshal(e["state"], &state)
	if len(now.Evidence) == 0 && (slices.Contains(evidenceStages, now.Stage) || slices.Contains(finished, state)) {
		found["no_evidence"] = true
	}
	return slices.Sorted(maps.Keys(found))
}

func (j *receiptJudge) firstOwner(ctx context.Context, form, id, owner string, moved bool, mem *receiptMemory) (string, int) {
	if !moved {
		switch {
		case mem.Assigned != "":
			return mem.Assigned, firstKnown
		case mem.FirstUnknown:
			j.pending++
			return "", firstUnverified
		}
	}
	remembered := func() (string, int) {
		j.pending++
		if mem.Assigned != "" {
			return mem.Assigned, firstKnown
		}
		return "", firstUnverified
	}
	if j.budget <= 0 {
		return remembered()
	}
	j.budget--
	raw, err := j.read.Log(ctx, form, ownerKey(id))
	if err != nil {
		return remembered()
	}
	h, err := ownerHistoryOf(raw, id)
	switch {
	case err != nil:
		return remembered()
	case len(bytes.TrimSpace(raw)) == 0 && owner == "" && mem.Assigned == "":
		return "", firstNone
	case mem.Assigned == "" && !h.known:
		mem.FirstUnknown = true
		j.pending++
		return "", firstUnverified
	case mem.Assigned == "":
		mem.Assigned, mem.FirstUnknown = h.first, false
	}
	first := mem.Assigned
	mem.Reassigned = mem.Reassigned || h.known && !j.seats.sameOwner(first, h.first) ||
		slices.ContainsFunc(h.later, func(o string) bool { return !j.seats.sameOwner(first, o) })
	return first, firstKnown
}

func (j *receiptJudge) writer(ctx context.Context, form, id, rn string, r receiptRecord, mem *receiptMemory) string {
	if v, ok := mem.Writers[rn]; ok {
		if v == writerUnknown {
			j.pending++
			return ""
		}
		return v
	}
	if j.budget <= 0 {
		j.pending++
		return ""
	}
	j.budget--
	raw, err := j.read.Log(ctx, form, "queue."+id+".receipts."+rn)
	if err != nil {
		j.pending++
		return ""
	}
	var writers []logWriter
	var written []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var rec struct {
			Version uint64    `json:"version"`
			At      string    `json:"at"`
			By      logWriter `json:"by"`
		}
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			j.pending++
			return ""
		}
		writers = append(writers, rec.By)
		written = append(written, rec.At)
	}
	if sc.Err() != nil {
		j.pending++
		return ""
	}
	if len(writers) == 0 || writers[0].Aria == "" {
		mem.Writers[rn] = writerUnknown
		j.pending++
		return ""
	}
	verdict := writerOK
	switch held := slices.ContainsFunc(writers[0].Roles, func(h heldRole) bool { return h.ID == r.By.Role }); {
	case len(writers) > 1:
		verdict = writerRewrote
	case writers[0].Aria != r.By.Aria:
		verdict = writerOther
	case !inReceiptEra(written[0]):
		mem.Writers[rn] = writerUnknown
		j.pending++
		return ""
	case held:
	case !j.listed[r.By.Role]:
		j.pending++
		return ""
	default:
		verdict = writerOther
	}
	mem.Writers[rn] = verdict
	return verdict
}

var receiptEraStart = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

func inReceiptEra(at string) bool {
	t, err := time.Parse(time.RFC3339, at)
	return err == nil && !t.Before(receiptEraStart)
}

type logWriter struct {
	Aria  string     `json:"aria"`
	Roles []heldRole `json:"roles"`
}

type heldRole struct {
	ID string `json:"id"`
}

func laterDue(before, after *string) bool {
	if before == nil || after == nil {
		return false
	}
	b, err1 := time.Parse(time.RFC3339, *before)
	a, err2 := time.Parse(time.RFC3339, *after)
	return err1 == nil && err2 == nil && a.After(b)
}

func canonical(raw json.RawMessage) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	out, _ := json.Marshal(v)
	return out
}

func cloneOrNew(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return maps.Clone(m)
}
