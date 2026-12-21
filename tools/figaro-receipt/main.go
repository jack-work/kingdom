package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	exitDone    = 0
	exitFault   = 1
	exitUsage   = 2
	maxWrites   = 3
	maxReads    = 3
	callTimeout = 30 * time.Second
	recordV     = 1
	typeMove    = "move"
	typeRenew   = "renew"
	envRole     = "FIGARO_RECEIPT_ROLE"
	envAria     = "FIGARO_ARIA"
	noSelfSpawn = "FIGARO_NO_SELF_SPAWN"
)

var (
	formID  = regexp.MustCompile(`^@([0-9a-f]{8}|[0-9a-f]{32})$`)
	ariaID  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	entryID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	eventID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	evRef   = regexp.MustCompile(`^[[:graph:]]{1,512}$`)
	revKey  = regexp.MustCompile(`^r([1-9][0-9]*)$`)
	setAt   = regexp.MustCompile(` @([0-9]+)$`)
)

type writer struct {
	Role string `json:"role"`
	Aria string `json:"aria"`
}

type record struct {
	V       int    `json:"v"`
	Rev     int    `json:"rev"`
	Event   string `json:"event"`
	Type    string `json:"type"`
	Stage   string `json:"stage"`
	Attempt int    `json:"attempt"`
	By      writer `json:"by"`
	Owner   string `json:"owner"`
	designation
	At       string   `json:"at"`
	Due      *string  `json:"due"`
	Evidence []string `json:"evidence"`
}

type request struct {
	form, entry, stage, event, state string
	owner                            string
	designation                      designation
	due                              *time.Time
	evidence                         []string
	by                               writer
}

type setAnswer struct {
	version   uint64
	unchanged bool
}

type figaro interface {
	Version(ctx context.Context, form string) (uint64, error)
	Show(ctx context.Context, form string) ([]byte, error)
	Set(ctx context.Context, form string, ifVersion uint64, key string, value []byte) (setAnswer, error)
	Log(ctx context.Context, form, key string) ([]byte, error)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Getenv, livePolicy, time.Now, dial))
}

func dial(bin string) figaro { return cli{bin: bin} }

type evidenceFlag []string

func (e *evidenceFlag) String() string { return strings.Join(*e, ",") }

func (e *evidenceFlag) Set(v string) error {
	*e = append(*e, v)
	return nil
}

func run(args []string, stdout, stderr io.Writer, getenv func(string) string, pol policy, now func() time.Time, connect func(string) figaro) int {
	fs := flag.NewFlagSet("figaro-receipt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var req request
	var due, bin, roles, kept string
	var dryRun bool
	var evidence evidenceFlag
	fs.StringVar(&req.form, "form", "", "queue form id (@8 or @32 hex)")
	fs.StringVar(&req.entry, "entry", "", "queue entry id")
	fs.StringVar(&req.stage, "stage", "", "receipt stage")
	fs.StringVar(&req.event, "event", "", "unique event id; a repeat is a no-op")
	fs.StringVar(&due, "due", "", "RFC3339 deadline for the next receipt, or none on a terminal stage")
	fs.Var(&evidence, "evidence", "evidence reference (repeatable)")
	fs.StringVar(&req.state, "state", "", "also set the entry's state (and state_at)")
	fs.StringVar(&req.owner, "owner", "", "role form that owns the next step (default the writer's role)")
	fs.StringVar(&req.designation.Target, "target", "", "at stage authorized: the declared target whose policy names the executor and verifier")
	fs.StringVar(&req.designation.Executor, "executor", "", "at stage authorized: the designated executor role form")
	fs.StringVar(&req.designation.Verifier, "verifier", "", "at stage authorized: the designated verifier role form")
	fs.StringVar(&bin, "figaro", "figaro", "figaro binary")
	fs.StringVar(&kept, "archive", "", "captains-log checkout that keeps the receipt history of an entry set done or cancelled, committed before the state is set; required with those states, no default")
	fs.BoolVar(&dryRun, "dry-run", false, "decide and print what would be recorded and archived; write nothing")
	fs.StringVar(&roles, "seats", defaultSeats(), "role seats file written by the kingdom, giving each role form its class")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	req.evidence = evidence
	req.by = writer{Role: getenv(envRole), Aria: getenv(envAria)}
	if err := req.parse(fs.NArg(), due, kept); err != nil {
		fmt.Fprintf(stderr, "figaro-receipt: %s\n", err)
		return exitUsage
	}
	seats, err := loadRoleSeats(roles)
	if err != nil {
		fmt.Fprintf(stderr, "figaro-receipt: %s\n", err)
		return exitFault
	}
	msg, err := produce(context.Background(), connect(bin), pol, seats, req, now, archive{dir: kept}, dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "figaro-receipt: %s queue.%s: %s\n", req.form, req.entry, err)
		return exitFault
	}
	fmt.Fprintln(stdout, msg)
	return exitDone
}

func (r *request) parse(extra int, due, kept string) error {
	switch {
	case extra > 0:
		return errors.New("no positional arguments")
	case !formID.MatchString(r.form):
		return fmt.Errorf("--form %q is not @ and 8 or 32 hex", r.form)
	case !entryID.MatchString(r.entry):
		return fmt.Errorf("--entry %q is not an entry id", r.entry)
	case !knownStage(r.stage):
		return fmt.Errorf("--stage %q is not a stage", r.stage)
	case !eventID.MatchString(r.event):
		return fmt.Errorf("--event %q is not an event id", r.event)
	case r.state != "" && !slices.Contains(contractStates, r.state):
		return fmt.Errorf("--state %q is not a work-order state (%s)", r.state, strings.Join(contractStates, "|"))
	case slices.Contains(statesNeedArchive, r.state) && r.stage != stageClosed:
		return fmt.Errorf("--state %s goes only with --stage %s", r.state, stageClosed)
	case slices.Contains(statesNeedArchive, r.state) && kept == "":
		return fmt.Errorf("--state %s needs --archive naming the captains-log checkout", r.state)
	case !formID.MatchString(r.by.Role):
		return fmt.Errorf("%s must name the writer's role form (@ and 8 or 32 hex)", envRole)
	case !ariaID.MatchString(r.by.Aria):
		return fmt.Errorf("%s must name the writer's aria (32 hex)", envAria)
	case r.owner == "":
		r.owner = r.by.Role
	case !formID.MatchString(r.owner):
		return fmt.Errorf("--owner %q is not @ and 8 or 32 hex", r.owner)
	}
	for _, e := range r.evidence {
		if !evRef.MatchString(e) {
			return errors.New("--evidence takes a reference without spaces, at most 512 bytes")
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(r.evidence)))) != len(r.evidence) {
		return errors.New("--evidence repeats a reference")
	}
	switch due {
	case "", "none":
	default:
		t, err := time.Parse(time.RFC3339, due)
		if err != nil {
			return fmt.Errorf("--due %q is not RFC3339 or none", due)
		}
		r.due = &t
	}
	return nil
}

func defaultSeats() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "figaro", "role-seats.json")
}

func produce(ctx context.Context, fig figaro, pol policy, seats *seating, req request, now func() time.Time, kept archive, dryRun bool) (string, error) {
	var last error
	for range maxWrites {
		version, body, err := readSteady(ctx, fig, req.form)
		if err != nil {
			return "", err
		}
		entry, err := entryOf(body, req.entry)
		if err != nil {
			return "", err
		}
		recs, err := history(entry)
		if err != nil {
			return "", err
		}
		if i := slices.IndexFunc(recs, func(r record) bool { return r.Event == req.event }); i >= 0 {
			if recs[i].Stage != req.stage {
				return "", fmt.Errorf("event %s is r%d at stage %s, not %s", req.event, i+1, recs[i].Stage, req.stage)
			}
			if !sameRequest(recs[i], entry, req) {
				return "", fmt.Errorf("event %s is r%d with other content", req.event, i+1)
			}
			return fmt.Sprintf("already recorded r%d", i+1), nil
		}
		if req.state == stateClaimed {
			if err := leased(entry); err != nil {
				return "", err
			}
		}
		o := orderOf(entry)
		if o.history, err = readOwnerHistory(ctx, fig, req.form, req.entry); err != nil {
			return "", err
		}
		rec, err := decide(pol, seats, o, req, recs, now().UTC())
		if err != nil {
			return "", err
		}
		if dryRun {
			return dryRunNote(req, rec, now().UTC()), nil
		}
		if !pol.writes {
			return "", fmt.Errorf("held: would record r%d %s %s; live producer writes are off", rec.Rev, rec.Type, rec.Stage)
		}
		if slices.Contains(statesNeedArchive, req.state) {
			if err := kept.keep(ctx, req, recs, now().UTC()); err != nil {
				return "", err
			}
		}
		next, err := withRecord(entry, rec, req.state)
		if err != nil {
			return "", err
		}
		answer, err := fig.Set(ctx, req.form, version, "queue."+req.entry, next)
		if err != nil {
			last = err
			continue
		}
		if err := readBack(ctx, fig, req, rec, next, answer); err != nil {
			return "", err
		}
		return fmt.Sprintf("recorded r%d %s %s at version %d", rec.Rev, rec.Type, rec.Stage, answer.version), nil
	}
	return "", fmt.Errorf("gave up after %d writes: %v", maxWrites, last)
}

func leased(entry map[string]json.RawMessage) error {
	var claim struct {
		Role       string `json:"role"`
		LeaseUntil string `json:"lease_until"`
	}
	if json.Unmarshal(entry["claimed_by"], &claim) != nil || claim.Role == "" {
		return fmt.Errorf("--state claimed needs the entry's claimed_by, written by the claim protocol, with role and lease_until")
	}
	if _, err := time.Parse(time.RFC3339, claim.LeaseUntil); err != nil {
		return fmt.Errorf("--state claimed needs claimed_by.lease_until as RFC3339")
	}
	return nil
}

func readSteady(ctx context.Context, fig figaro, form string) (uint64, []byte, error) {
	for range maxReads {
		before, err := fig.Version(ctx, form)
		if err != nil {
			return 0, nil, err
		}
		body, err := fig.Show(ctx, form)
		if err != nil {
			return 0, nil, err
		}
		after, err := fig.Version(ctx, form)
		if err != nil {
			return 0, nil, err
		}
		if before == after {
			return before, body, nil
		}
	}
	return 0, nil, fmt.Errorf("the form kept moving across %d reads", maxReads)
}

func entryOf(body []byte, id string) (map[string]json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("form does not decode: %v", err)
	}
	var queue map[string]json.RawMessage
	if err := json.Unmarshal(top["queue"], &queue); err != nil && top["queue"] != nil {
		return nil, fmt.Errorf("queue is not an object")
	}
	raw, ok := queue[id]
	if !ok {
		return nil, fmt.Errorf("no such entry")
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
		return nil, fmt.Errorf("entry is not an object")
	}
	return entry, nil
}

func history(entry map[string]json.RawMessage) ([]record, error) {
	headRaw, hasHead := entry["receipt"]
	allRaw, hasAll := entry["receipts"]
	if !hasHead && !hasAll {
		return nil, nil
	}
	if hasHead != hasAll {
		return nil, fmt.Errorf("malformed receipts: receipt and receipts must come together")
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(allRaw, &all); err != nil || len(all) == 0 {
		return nil, fmt.Errorf("malformed receipts: receipts is not a non-empty object")
	}
	recs := make([]record, len(all))
	for key, raw := range all {
		m := revKey.FindStringSubmatch(key)
		if m == nil {
			return nil, fmt.Errorf("malformed receipts: key %q", key)
		}
		n, _ := strconv.Atoi(m[1])
		if n > len(all) {
			return nil, fmt.Errorf("malformed receipts: %s past %d records", key, len(all))
		}
		rec, err := decodeRecord(raw)
		if err != nil || rec.Rev != n {
			return nil, fmt.Errorf("malformed receipts: %s does not decode as rev %d", key, n)
		}
		recs[n-1] = rec
	}
	head, err := decodeRecord(headRaw)
	if err != nil || !reflect.DeepEqual(head, recs[len(recs)-1]) {
		return nil, fmt.Errorf("malformed receipts: receipt is not r%d", len(recs))
	}
	return recs, nil
}

func decodeRecord(raw json.RawMessage) (record, error) {
	var rec record
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return record{}, err
	}
	if rec.V != recordV || rec.Event == "" || !knownStage(rec.Stage) || rec.Attempt < 1 || !formID.MatchString(rec.Owner) {
		return record{}, errors.New("bad record")
	}
	return rec, nil
}

func orderOf(entry map[string]json.RawMessage) order {
	var o order
	json.Unmarshal(entry["owner"], &o.owner)
	json.Unmarshal(entry["kind"], &o.kind)
	_, o.targeted = entry["target"]
	return o
}

func readOwnerHistory(ctx context.Context, fig figaro, form, entry string) (ownerHistory, error) {
	raw, err := fig.Log(ctx, form, ownerKey(entry))
	if err != nil {
		return ownerHistory{}, err
	}
	return ownerHistoryOf(raw, entry)
}

func decide(pol policy, seats *seating, o order, req request, recs []record, now time.Time) (record, error) {
	rec := record{
		V: recordV, Rev: len(recs) + 1, Event: req.event, Type: typeMove, Stage: req.stage,
		Attempt: 1, By: req.by, Owner: req.owner, At: now.Format(time.RFC3339), Evidence: slices.Clip(append([]string{}, req.evidence...)),
	}
	first := o.history.first
	switch {
	case !o.history.known:
		return record{}, errors.New("the entry's first owner is not in its form log")
	case !seats.sameOwner(first, o.owner) || slices.ContainsFunc(o.history.later, func(later string) bool { return !seats.sameOwner(first, later) }):
		return record{}, fmt.Errorf("owner_changed: the entry was posted to %q and its owner was rewritten since", first)
	}
	assigned, ok := seats.resolve(first)
	if !ok {
		return record{}, fmt.Errorf("entry owner %q is no role in the role seats file", first)
	}
	from, responsible := "", assigned
	if len(recs) > 0 {
		head := recs[len(recs)-1]
		from, rec.Attempt, responsible = head.Stage, head.Attempt, head.Owner
		if head.Stage == req.stage {
			rec.Type = typeRenew
		}
	}
	terminal := slices.Contains(terminalStages, req.stage)
	switch {
	case terminal && req.due != nil:
		return record{}, fmt.Errorf("terminal stage %s takes no due", req.stage)
	case !terminal && req.due == nil:
		return record{}, fmt.Errorf("stage %s needs --due", req.stage)
	case !terminal && !req.due.After(now):
		return record{}, fmt.Errorf("--due is not in the future")
	}
	if req.due != nil {
		d := req.due.UTC().Format(time.RFC3339)
		rec.Due = &d
	}
	if rec.Type == typeRenew {
		if !pol.mayRenew(seats.class, req.by.Role, req.stage) {
			return record{}, fmt.Errorf("role %s may not renew stage %s", req.by.Role, req.stage)
		}
		head := recs[len(recs)-1]
		if req.owner != head.Owner {
			return record{}, fmt.Errorf("a renewal keeps the next owner %s", head.Owner)
		}
		if prev, err := time.Parse(time.RFC3339, deref(head.Due)); err == nil && !req.due.After(prev) {
			return record{}, fmt.Errorf("a renewal must move due later than r%d's", head.Rev)
		}
	} else if !pol.mayMove(seats.class, req.by.Role, from, req.stage) {
		return record{}, fmt.Errorf("role %s may not move %s to %s", req.by.Role, orNone(from), req.stage)
	} else if _, ok := seats.class[req.owner]; !ok {
		return record{}, fmt.Errorf("next owner %s is no role in the role seats file", req.owner)
	} else if !seats.mayOwnNext(assigned, req.owner) {
		return record{}, fmt.Errorf("next owner %s is outside the order's regiment and not a cross-regiment role", req.owner)
	}
	ordinary := rec.Stage == stageVerified && rec.Type == typeMove && from == stageReview
	if ordinary {
		if err := seats.verifyOrdinary(req.form, o, assigned, req.by.Role, recs); err != nil {
			return record{}, err
		}
	}
	d, err := seats.designate(req, rec, recs, ordinary)
	if err != nil {
		return record{}, err
	}
	rec.designation = d
	if len(rec.Evidence) == 0 && slices.Contains(stagesNeedEvidence, req.stage) {
		return record{}, fmt.Errorf("stage %s needs --evidence", req.stage)
	}
	if req.by.Role != responsible {
		return record{}, fmt.Errorf("role %s is not the responsible role %s", req.by.Role, responsible)
	}
	return rec, nil
}

func sameRequest(rec record, entry map[string]json.RawMessage, req request) bool {
	due := ""
	if req.due != nil {
		due = req.due.UTC().Format(time.RFC3339)
	}
	var state string
	json.Unmarshal(entry["state"], &state)
	inherited := req.designation == designation{} && rec.Stage != stageAuthorized
	return rec.By == req.by && rec.Owner == req.owner && deref(rec.Due) == due && (inherited || rec.designation == req.designation) &&
		slices.Equal(rec.Evidence, req.evidence) && (req.state == "" || req.state == state)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func orNone(s string) string {
	if s == "" {
		return "(no receipt)"
	}
	return s
}

func withRecord(entry map[string]json.RawMessage, rec record, state string) ([]byte, error) {
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	all := map[string]json.RawMessage{}
	if raw, ok := entry["receipts"]; ok {
		if err := json.Unmarshal(raw, &all); err != nil {
			return nil, err
		}
	}
	all[fmt.Sprintf("r%d", rec.Rev)] = recRaw
	allRaw, err := json.Marshal(all)
	if err != nil {
		return nil, err
	}
	next := make(map[string]json.RawMessage, len(entry)+4)
	for k, v := range entry {
		next[k] = v
	}
	next["receipts"], next["receipt"] = allRaw, recRaw
	if state != "" {
		next["state"], _ = json.Marshal(state)
		next["state_at"], _ = json.Marshal(rec.At)
	}
	return json.Marshal(next)
}

func readBack(ctx context.Context, fig figaro, req request, rec record, wrote []byte, answer setAnswer) error {
	version, body, err := readSteady(ctx, fig, req.form)
	if err != nil {
		return fmt.Errorf("read-back: %v", err)
	}
	entry, err := entryOf(body, req.entry)
	if err != nil {
		return fmt.Errorf("read-back: %v", err)
	}
	recs, err := history(entry)
	if err != nil {
		return fmt.Errorf("read-back: %v", err)
	}
	if len(recs) < rec.Rev || !reflect.DeepEqual(recs[rec.Rev-1], rec) {
		return fmt.Errorf("read-back: r%d is not the record written", rec.Rev)
	}
	if answer.unchanged {
		return fmt.Errorf("read-back: figaro answered unchanged at version %d", answer.version)
	}
	if version != answer.version {
		return nil
	}
	got, _ := json.Marshal(entry)
	if keys := differingKeys(wrote, got); len(keys) > 0 {
		return fmt.Errorf("read-back at version %d differs in %s", version, strings.Join(keys, ", "))
	}
	return nil
}

func differingKeys(a, b []byte) []string {
	var x, y map[string]any
	json.Unmarshal(a, &x)
	json.Unmarshal(b, &y)
	var out []string
	for k := range x {
		if !reflect.DeepEqual(x[k], y[k]) {
			out = append(out, k)
		}
	}
	for k := range y {
		if _, ok := x[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

type cli struct{ bin string }

func (c cli) Version(ctx context.Context, form string) (uint64, error) {
	out, _, err := c.call(ctx, "form", "show", "--id", form, "--version")
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || v == 0 {
		return 0, fmt.Errorf("figaro form show --version: not a version")
	}
	return v, nil
}

func (c cli) Show(ctx context.Context, form string) ([]byte, error) {
	out, _, err := c.call(ctx, "form", "show", "--id", form, "-j")
	return out, err
}

func (c cli) Set(ctx context.Context, form string, ifVersion uint64, key string, value []byte) (setAnswer, error) {
	_, errOut, err := c.call(ctx, "set", "--id", form, "--if-version", strconv.FormatUint(ifVersion, 10), key, string(value))
	if err != nil {
		return setAnswer{}, err
	}
	lines := strings.Split(strings.TrimSpace(errOut), "\n")
	last := lines[len(lines)-1]
	answer := setAnswer{unchanged: strings.HasPrefix(last, "unchanged:")}
	if m := setAt.FindStringSubmatch(last); m != nil {
		answer.version, _ = strconv.ParseUint(m[1], 10, 64)
	}
	return answer, nil
}

func (c cli) Log(ctx context.Context, form, key string) ([]byte, error) {
	out, _, err := c.call(ctx, "form", "log", form, "-k", key, "-n", "1000", "-j")
	return out, err
}

func (c cli) call(ctx context.Context, args ...string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, noSelfSpawn+"=") }), noSelfSpawn+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, stderr.String(), nil
	}
	return nil, "", fmt.Errorf("figaro %s: %s", args[0], firstOf(safeLine(stderr.String()), err.Error()))
}

func safeLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if strings.Contains(line, "{") || len(line) > 200 {
		return "(output withheld)"
	}
	return line
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func dryRunNote(req request, rec record, now time.Time) string {
	note := fmt.Sprintf("dry run: would record r%d %s %s", rec.Rev, rec.Type, rec.Stage)
	if slices.Contains(statesNeedArchive, req.state) {
		note += ", after archiving " + archiveName(req, now)
	}
	return note
}
