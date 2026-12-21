package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"time"
)

const (
	stageClosed     = "closed"
	writerOK        = "ok"
	writerOther     = "mismatch"
	writerRewrote   = "rewritten"
	logReadsPerTick = 32
)

var (
	revKey         = regexp.MustCompile(`^r([1-9][0-9]*)$`)
	fullAriaID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	evidenceStages = []string{"live", "verified", "stopped", "rolled_back", stageClosed}
	handOffs       = map[string][]string{
		"":            {"posted", "claimed"},
		"posted":      {"claimed", stageClosed},
		"claimed":     {"building", "posted", stageClosed},
		"building":    {"review", stageClosed},
		"review":      {"frozen", "building", stageClosed},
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
		"edge":       {"ordered"},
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
	At       string   `json:"at"`
	Due      *string  `json:"due"`
	Evidence []string `json:"evidence"`
}

func (r receiptRecord) valid() bool {
	_, knownStage := handOffs[r.Stage]
	if r.V != 1 || r.Event == "" || !knownStage || r.Stage == "" || r.Attempt < 1 || r.By.Role == "" || !fullAriaID.MatchString(r.By.Aria) {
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

type receiptMemory struct {
	Queue      string            `json:"queue"`
	Entry      string            `json:"entry"`
	MaxRev     int               `json:"max_rev"`
	MaxAttempt int               `json:"max_attempt"`
	Digests    map[string]string `json:"digests"`
	Writers    map[string]string `json:"writers"`
}

type queueRead struct {
	form    string
	entries map[string]json.RawMessage
}

type receiptJudge struct {
	read    fleetReader
	classes map[string]string
	now     time.Time
	budget  int
	pending int
}

func roleClasses(m manifest) map[string]string {
	out := map[string]string{}
	for _, s := range m.Roles {
		if !exactFormID.MatchString(s.Form) || s.Seat == "" && !slices.Contains(s.Managed, "chartered.seat") {
			continue
		}
		out[s.Form] = "other"
		if _, ok := stageOwners[s.Seat]; ok {
			out[s.Form] = s.Seat
		}
	}
	return out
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
			_, hasHead := e["receipt"]
			_, hasHistory := e["receipts"]
			if !hasHead && !hasHistory {
				continue
			}
			key := name + "/" + id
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
	var before *receiptRecord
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
		class, known := j.classes[r.By.Role]
		if !known {
			found["owner_unknown"] = true
		}
		owns := !known || slices.Contains(stageOwners[class], r.Stage)
		if before != nil && r.Attempt < before.Attempt {
			found["stale_attempt"] = true
		}
		from := ""
		if before != nil {
			from = before.Stage
		}
		switch {
		case r.Type == "renew" && (!owns || before == nil || before.Stage != r.Stage || before.Attempt != r.Attempt || !laterDue(before.Due, r.Due)):
			found["bad_renewal"] = true
		case r.Type == "move" && (!owns || !(n > 1 && before == nil) && !slices.Contains(handOffs[from], r.Stage)):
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

func (j *receiptJudge) writer(ctx context.Context, form, id, rn string, r receiptRecord, mem *receiptMemory) string {
	if v, ok := mem.Writers[rn]; ok {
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
	var writers []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var rec struct {
			Version uint64 `json:"version"`
			By      struct {
				Aria string `json:"aria"`
			} `json:"by"`
		}
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			j.pending++
			return ""
		}
		writers = append(writers, rec.By.Aria)
	}
	if sc.Err() != nil || len(writers) == 0 || writers[0] == "" {
		j.pending++
		return ""
	}
	verdict := writerOK
	switch {
	case len(writers) > 1:
		verdict = writerRewrote
	case writers[0] != r.By.Aria:
		verdict = writerOther
	}
	mem.Writers[rn] = verdict
	return verdict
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
