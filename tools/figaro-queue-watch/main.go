package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	exitClean        = 0
	exitFault        = 1
	exitUsage        = 2
	callerLabel      = "figaro-queue-watch"
	noSelfSpawn      = "FIGARO_NO_SELF_SPAWN"
	callTimeout      = 30 * time.Second
	checkTimeout     = 45 * time.Second
	stateName        = "figaro-queue-watch"
	clockStateName   = "figaro-clock-watch"
	deliverStateName = "figaro-clock-deliver"
	deliverTimeout   = 90 * time.Second
	landedTurns      = "20"
)

var (
	exactFormID = regexp.MustCompile(`^@([0-9a-f]{8}|[0-9a-f]{32})$`)
	callerEnv   = []string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER", noSelfSpawn}
	finished    = []string{"done", "cancelled"}
	leaseKeys   = []string{"at", "lease_until"}
	errBusy     = errors.New("another tick holds the lock")
)

type manifest struct {
	Roles  []seat  `json:"roles"`
	Figaro string  `json:"figaro"`
	Queues []queue `json:"queues"`
}

type queue struct {
	Name     string   `json:"name"`
	Form     string   `json:"form"`
	Owner    string   `json:"owner"`
	Studiers []string `json:"studiers"`
	lost     bool
}

func (q queue) targets() []string {
	var out []string
	for _, t := range append([]string{q.Owner}, q.Studiers...) {
		if exactFormID.MatchString(t) && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

type figaro interface {
	Read(ctx context.Context, form string) ([]byte, error)
	Send(ctx context.Context, role, text string) error
	Landed(ctx context.Context, role, key string) (bool, error)
}

type openEntry struct {
	digest string
	state  string
	title  string
}

type ledger struct {
	Targets map[string]map[string]string `json:"targets"`
	Pending map[string]pendingNote       `json:"pending,omitempty"`
}

type pendingNote struct {
	Key    string            `json:"key"`
	Covers map[string]string `json:"covers"`
}

type watcher struct {
	fig    figaro
	dir    string
	dryRun bool
	log    *log.Logger
	mu     sync.Mutex
	out    io.Writer
}

type reach struct{ figaro, ingest string }

func main() { os.Exit(run(os.Args[1:], reach{"figaro", ingestURL}, os.Stdout, os.Stderr)) }

func run(args []string, to reach, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("figaro-queue-watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: figaro-queue-watch [--dry-run | --health | --clock] [--manifest <roles.json>] [--seats <role-seats.json>] [--state <dir>] [--delivery <dir>] [--failover <dir>]")
		fmt.Fprintln(stderr, "       figaro-queue-watch --deliver --token-command <cmd> [--clock-state <dir>] [--state <dir>]")
		fmt.Fprintln(stderr, "\nTell each queue form's owner and studiers when its open entries change. Exit 0 ran, 1 fault, 2 usage.")
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}
	path := fs.String("manifest", defaultManifest(), "role manifest written by the kingdom")
	seats := fs.String("seats", "", "role seats file written by the kingdom, giving each role form its class for --clock (default role-seats.json beside --manifest)")
	dir := fs.String("state", "", "where state is kept (default "+defaultState(stateName)+", or "+defaultState(clockStateName)+" with --clock)")
	deliveryDir := fs.String("delivery", "", "with --clock: the delivery agent's state directory; the clock prunes the outbox through the agent's ack and judges ack_missing (unset: agent off, nothing read)")
	failoverDir := fs.String("failover", "", "with --clock: figaro-seat-failover's state directory; the clock opens failover/run/silent after ten minutes without a clean run, failover/lines/undelivered when a message has waited ten minutes, and failover/run/paused while it is paused (unset: not watched)")
	deliver := fs.Bool("deliver", false, "send the clock's snapshot and unacked events to "+ingestURL+" once and record the ack under --state; never calls figaro; exit 1 if nothing was acknowledged")
	clockState := fs.String("clock-state", "", "with --deliver: the clock's state directory, read only (default "+defaultState(clockStateName)+")")
	tokenCmd := fs.String("token-command", "", "with --deliver: shell command printing the bearer token for scope-ingest")
	health := fs.Bool("health", false, "report current fleet and lease status as JSON without messages or changes; exit 1 if incomplete")
	dryRun := fs.Bool("dry-run", false, "print what a tick would send; send nothing, record nothing")
	clockCheck := fs.Bool("clock", false, "judge leases and sources with read-only figaro calls; keep status.json and an alert spool under --state; never send; exit 1 if any source is unknown")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitClean
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "figaro-queue-watch: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return exitUsage
	}
	logger := log.New(stderr, "figaro-queue-watch: ", 0)
	if *deliver {
		if *clockCheck || *health || *dryRun || *deliveryDir != "" || *failoverDir != "" {
			fmt.Fprintln(stderr, "figaro-queue-watch: --deliver excludes --clock, --health, --dry-run, --delivery and --failover")
			return exitUsage
		}
		host, _ := os.Hostname()
		return deliverOnce(cmp.Or(*clockState, defaultState(clockStateName)), cmp.Or(*dir, defaultState(deliverStateName)), newHTTPSink(to.ingest, host, tokenCommand(*tokenCmd)), logger)
	}
	if *clockState != "" || *tokenCmd != "" {
		fmt.Fprintln(stderr, "figaro-queue-watch: --clock-state and --token-command go with --deliver")
		return exitUsage
	}
	m, problems, err := loadManifest(*path)
	if err != nil {
		logger.Print(err)
		return exitFault
	}
	m.Figaro = cmp.Or(m.Figaro, to.figaro)
	for _, p := range problems {
		logger.Print(p)
	}
	if *health && *dryRun || *clockCheck && (*health || *dryRun) {
		fmt.Fprintln(stderr, "figaro-queue-watch: --dry-run, --health and --clock exclude each other")
		return exitUsage
	}
	if (*deliveryDir != "" || *failoverDir != "") && !*clockCheck {
		fmt.Fprintln(stderr, "figaro-queue-watch: --delivery and --failover go with --clock")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	followed := followIndexes(ctx, &m, cli{bin: m.Figaro}.Read)
	cancel()
	for _, p := range followed {
		logger.Print(p)
	}
	if *clockCheck {
		return clockTick(m, len(problems), cmp.Or(*seats, filepath.Join(filepath.Dir(*path), "role-seats.json")), cmp.Or(*dir, defaultState(clockStateName)), *deliveryDir, *failoverDir, logger)
	}
	if *health {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		return audit(ctx, readCLI{cli{bin: m.Figaro}}, m, len(problems), time.Now(), stdout)
	}
	*dir = cmp.Or(*dir, defaultState(stateName))
	if !*dryRun {
		unlock, err := lock(*dir)
		if errors.Is(err, errBusy) {
			logger.Print(err)
			return exitClean
		}
		if err != nil {
			logger.Print(err)
			return exitFault
		}
		defer unlock()
	}
	w := &watcher{fig: cli{bin: m.Figaro}, dir: *dir, dryRun: *dryRun, log: logger, out: stdout}
	if !w.tick(context.Background(), m.Queues) {
		return exitFault
	}
	return exitClean
}

func defaultManifest() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "figaro", "roles.json")
}

func defaultState(name string) string {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", name)
}

func loadManifest(path string) (manifest, []string, error) {
	var m manifest
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, nil, fmt.Errorf("manifest: %w", err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	var problems []string
	var kept []queue
	seen := map[string]bool{}
	for _, q := range m.Queues {
		switch {
		case !exactFormID.MatchString(q.Form):
			problems = append(problems, fmt.Sprintf("queue %q: form %q is not an exact form id, skipped", q.Name, q.Form))
			continue
		case seen[q.Form]:
			problems = append(problems, fmt.Sprintf("queue %q: form %s listed twice, skipped", q.Name, q.Form))
			continue
		}
		for _, t := range append([]string{q.Owner}, q.Studiers...) {
			if !exactFormID.MatchString(t) {
				problems = append(problems, fmt.Sprintf("queue %q: role %q is not an exact form id, not told", q.Name, t))
			}
		}
		if len(q.targets()) == 0 {
			problems = append(problems, fmt.Sprintf("queue %q: no role to tell, skipped", q.Name))
			continue
		}
		seen[q.Form] = true
		kept = append(kept, q)
	}
	if len(kept) == 0 && len(m.Roles) == 0 {
		problems = append(problems, fmt.Sprintf("manifest %s lists no role and no queue to watch", path))
	}
	m.Queues = kept
	return m, problems, nil
}

func lock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, fmt.Errorf("state lock: %w", err)
	}
	return func() { f.Close() }, nil
}

func (w *watcher) tick(ctx context.Context, queues []queue) bool {
	var wg sync.WaitGroup
	var mu sync.Mutex
	delivered := true
	for _, q := range queues {
		wg.Go(func() {
			if !w.watch(ctx, q) {
				mu.Lock()
				delivered = false
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return delivered
}

func (w *watcher) watch(ctx context.Context, q queue) bool {
	if q.lost {
		return true
	}
	raw, err := w.fig.Read(ctx, q.Form)
	if err != nil {
		w.log.Printf("%s %s: skipped: %v", q.Name, q.Form, err)
		return true
	}
	open, ignored, err := watermark(raw)
	if err != nil {
		w.log.Printf("%s %s: skipped: %v", q.Name, q.Form, err)
		return true
	}
	if len(ignored) > 0 {
		w.log.Printf("%s %s: entries that are not objects, ignored: %s", q.Name, q.Form, strings.Join(ignored, ", "))
	}
	path := filepath.Join(w.dir, strings.TrimPrefix(q.Form, "@")+".json")
	last, err := loadLedger(path)
	if err != nil {
		w.log.Printf("%s %s: watermark unreadable, recorded afresh: %v", q.Name, q.Form, err)
	}
	now := make(map[string]string, len(open))
	for id, e := range open {
		now[id] = e.digest
	}
	next := ledger{Targets: map[string]map[string]string{}, Pending: map[string]pendingNote{}}
	delivered := true
	for _, role := range q.targets() {
		prev, seen := last.Targets[role]
		if p, held := last.Pending[role]; held && !w.dryRun {
			landed, err := w.fig.Landed(ctx, role, p.Key)
			if err != nil {
				w.log.Printf("%s %s: whether %s got %s is unknown, nothing sent this tick: %v", q.Name, q.Form, role, p.Key, err)
				if seen {
					next.Targets[role] = prev
				}
				next.Pending[role] = p
				delivered = false
				continue
			}
			if landed {
				w.log.Printf("%s %s: %s holds %s from an earlier tick: delivered", q.Name, q.Form, role, p.Key)
				prev, seen = p.Covers, true
			}
		}
		changed := changedIDs(prev, open)
		if !seen || len(changed) == 0 {
			next.Targets[role] = now
			continue
		}
		key := noteKey(q, role, now)
		text := message(q, changed, open) + " [" + key + "]"
		if w.dryRun {
			w.say("would tell %s: %s", role, text)
			continue
		}
		if err := w.fig.Send(ctx, role, text); err != nil {
			w.log.Printf("%s %s: telling %s failed, kept for the next tick: %v", q.Name, q.Form, role, err)
			next.Targets[role] = prev
			next.Pending[role] = pendingNote{Key: key, Covers: now}
			delivered = false
			continue
		}
		w.say("told %s: %s", role, text)
		next.Targets[role] = now
	}
	if len(next.Pending) == 0 {
		next.Pending = nil
	}
	if w.dryRun || sameLedger(last, next) {
		return delivered
	}
	if err := saveLedger(path, next); err != nil {
		w.log.Printf("%s %s: watermark not saved: %v", q.Name, q.Form, err)
		return false
	}
	return delivered
}

func noteKey(q queue, role string, covers map[string]string) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\n%s\n", q.Form, role)
	for _, id := range slices.Sorted(maps.Keys(covers)) {
		fmt.Fprintf(sum, "%s %s\n", id, covers[id])
	}
	return "qw-" + hex.EncodeToString(sum.Sum(nil)[:8])
}

func (w *watcher) say(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fmt.Fprintf(w.out, format+"\n", args...)
}

func watermark(raw []byte) (map[string]openEntry, []string, error) {
	var form map[string]json.RawMessage
	if err := json.Unmarshal(raw, &form); err != nil {
		return nil, nil, fmt.Errorf("form is not a JSON object: %w", err)
	}
	open := map[string]openEntry{}
	queued, err := entriesOf(form)
	if err != nil {
		return nil, nil, err
	}
	if len(queued) == 0 || string(queued) == "null" {
		return open, nil, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(queued, &entries); err != nil {
		return nil, nil, errors.New("queue is not an object")
	}
	var ignored []string
	for id, body := range entries {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var e map[string]any
		if err := dec.Decode(&e); err != nil || e == nil {
			ignored = append(ignored, id)
			continue
		}
		state, _ := e["state"].(string)
		if slices.Contains(finished, state) {
			continue
		}
		if claim, ok := e["claimed_by"].(map[string]any); ok {
			for _, k := range leaseKeys {
				delete(claim, k)
			}
		}
		canon, err := json.Marshal(e)
		if err != nil {
			ignored = append(ignored, id)
			continue
		}
		sum := sha256.Sum256(canon)
		open[id] = openEntry{digest: hex.EncodeToString(sum[:16]), state: state}
		if strings.HasPrefix(id, "@") {
			title, _ := e["title"].(string)
			open[id] = openEntry{digest: open[id].digest, state: state, title: title}
		}
	}
	slices.Sort(ignored)
	return open, ignored, nil
}

func changedIDs(prev map[string]string, open map[string]openEntry) []string {
	var ids []string
	for id, e := range open {
		if prev[id] != e.digest {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func message(q queue, changed []string, open map[string]openEntry) string {
	parts := make([]string, len(changed))
	for i, id := range changed {
		parts[i] = fmt.Sprintf("%s (%s)", id, cmp.Or(open[id].state, "no state"))
		if title := open[id].title; title != "" {
			parts[i] = fmt.Sprintf("%s %q (%s)", id, title, cmp.Or(open[id].state, "no state"))
		}
	}
	return fmt.Sprintf("Queue %s (%s) changed: %s.", q.Name, q.Form, strings.Join(parts, ", "))
}

func loadLedger(path string) (ledger, error) {
	var l ledger
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		return ledger{}, err
	}
	return l, nil
}

func saveLedger(path string, l ledger) error {
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func sameLedger(a, b ledger) bool {
	return maps.EqualFunc(a.Targets, b.Targets, func(x, y map[string]string) bool { return maps.Equal(x, y) }) &&
		maps.EqualFunc(a.Pending, b.Pending, func(x, y pendingNote) bool { return x.Key == y.Key && maps.Equal(x.Covers, y.Covers) })
}

type cli struct{ bin string }

func (c cli) Read(ctx context.Context, form string) ([]byte, error) {
	return c.call(ctx, "form show", "form", "show", "--id", form, "-j")
}

func (c cli) Send(ctx context.Context, role, text string) error {
	_, err := c.call(ctx, "send", "send", "-f", "--id", role, "--", text)
	return err
}

func (c cli) Landed(ctx context.Context, role, key string) (bool, error) {
	raw, err := c.call(ctx, "form show", "form", "show", "--id", role, "-j")
	if err != nil {
		return false, err
	}
	var f map[string]json.RawMessage
	var aria string
	if json.Unmarshal(raw, &f) != nil || json.Unmarshal(f["target-aria"], &aria) != nil || aria == "" {
		return false, fmt.Errorf("role %s names no target-aria", role)
	}
	queued, err := c.call(ctx, "queue ls", "queue", "ls", "--id", aria, "-j")
	if err != nil {
		return false, err
	}
	if bytes.Contains(queued, []byte(key)) {
		return true, nil
	}
	shown, err := c.call(ctx, "show", "show", aria, "-n", landedTurns, "-j")
	if err != nil {
		return false, err
	}
	return bytes.Contains(shown, []byte(key)), nil
}

func (c cli) call(ctx context.Context, verb string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Env = append(withoutCallerEnv(os.Environ()), "FIGARO_CALLER="+callerLabel, noSelfSpawn+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("figaro %s: %s", verb, firstLine(stderr.String(), err.Error()))
	}
	return out, nil
}

func withoutCallerEnv(env []string) []string {
	kept := make([]string, 0, len(env)+1)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(callerEnv, key) {
			kept = append(kept, kv)
		}
	}
	return kept
}

func firstLine(texts ...string) string {
	for _, t := range texts {
		if t = strings.TrimSpace(t); t != "" {
			line, _, _ := strings.Cut(t, "\n")
			return line
		}
	}
	return ""
}
