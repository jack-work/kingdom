package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"figaro-failover-alarm/king"
)

const (
	programName = "figaro-failover-alarm"
	stateFile   = "alarm.json"
	holdFile    = "hold.json"
	lockFile    = "lock"
	runTimeout  = 5 * time.Minute

	exitClean = 0
	exitFault = 1
	exitUsage = 2
)

const usage = `Usage: figaro-failover-alarm run --king <form> --failover-state <dir> --route <name> [--act] [--state <dir>] [--spare <dir>] [--hush <program>]
       figaro-failover-alarm begin [--state <dir>]
       figaro-failover-alarm hold --by <who> --for <duration> <why>
       figaro-failover-alarm release
       figaro-failover-alarm status

Hears it when the seat failover is silent, paused or cannot deliver. It moves no seat.
  run      one check; the timer calls it. Bad at two checks: the King is told. No answer in 30 minutes: Gluck gets one Telegram.
           --act: the failover is set to act, so a shadow is a fault. --spare: where to remember if the state cannot be written.
  begin    for the switch that enables it: an empty memory, where there is none. Without it no Telegram goes for twelve hours,
           because a lost memory may have held one.
  hold     say nothing for a while, two hours at most, for work that stops figaro. For the King, and for the script of any take on Merlin.
  release  end the hold now.
  status   what the last run saw; exit 1 if it is over 15 minutes old or an alarm is open.
Exit 0 fine, 1 fault, 2 usage.
`

var errBusy = errors.New("another run holds the lock")

var exactFormID = regexp.MustCompile(`\A@([0-9a-f]{8}|[0-9a-f]{32})\z`)

type hold struct {
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
	By    string    `json:"by"`
	Why   string    `json:"why"`
}

func (h hold) valid(now time.Time) error {
	switch length := h.Until.Sub(h.From); {
	case h.By == "" || h.Why == "":
		return errors.New("a hold names its writer and its reason")
	case length <= 0 || length > holdAtMost:
		return errors.New("a hold lasts two hours at most")
	case h.From.Sub(now) > clockSlack:
		return errors.New("a hold cannot begin in the future")
	}
	return nil
}

type names struct{ figaro, failover, hush string }

func main() {
	os.Exit(cli(os.Args[1:], names{"figaro", "figaro-seat-failover", "hush"}, time.Now, os.Stdout, os.Stderr))
}

func cli(args []string, call names, now func() time.Time, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := flags.String("state", defaultState(), "")
	role := flags.String("king", "", "")
	failover := flags.String("failover-state", "", "")
	route := flags.String("route", "", "")
	acts := flags.Bool("act", false, "")
	spare := flags.String("spare", "", "")
	hush := flags.String("hush", call.hush, "")
	by := flags.String("by", "", "")
	length := flags.Duration("for", 0, "")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitClean
		}
		return exitUsage
	}
	logger := log.New(stderr, programName+": ", 0)
	fail := func(err error) int {
		if err == nil {
			return exitClean
		}
		logger.Print(err)
		return exitFault
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return exitClean
	case "run":
		if !exactFormID.MatchString(*role) || *failover == "" || flags.NArg() > 0 || strings.TrimSpace(*route) == "" || strings.EqualFold(strings.TrimSpace(*route), nobody) {
			fmt.Fprint(stderr, usage)
			return exitUsage
		}
		out := programs{Figaro: king.Figaro{Bin: call.figaro, Caller: programName, Limit: callTimeout}, failover: call.failover, dir: *failover, acts: *acts, hush: *hush, route: *route, now: now}
		return fail(runOnce(store{*dir, *spare}, *role, out, now(), logger))
	case "begin":
		return fail(begin(*dir, stdout))
	case "hold":
		return fail(writeHold(*dir, hold{From: now(), Until: now().Add(*length), By: *by, Why: strings.Join(flags.Args(), " ")}, now(), stdout))
	case "release":
		if err := os.Remove(filepath.Join(*dir, holdFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
		fmt.Fprintln(stdout, "no hold")
		return exitClean
	case "status":
		return showStatus(*dir, now(), stdout, stderr)
	}
	fmt.Fprint(stderr, usage)
	return exitUsage
}

type store struct{ dir, spare string }

func (s store) places() []string {
	if s.spare == "" {
		return []string{s.dir}
	}
	return []string{s.dir, s.spare}
}

func (s store) load(now time.Time, logger *log.Logger) *state {
	var newest *state
	for _, dir := range s.places() {
		st, err := readState(dir)
		if err != nil {
			logger.Printf("the state in %s is set aside: %v", dir, err)
			name := filepath.Join(dir, stateFile)
			if err := os.Rename(name, name+".corrupt-"+now.UTC().Format("20060102T150405Z")); err != nil {
				logger.Print(err)
			}
		}
		if st != nil && (newest == nil || !st.LastRun.Before(newest.LastRun)) {
			newest = st
		}
	}
	return newest
}

func (s store) save(st *state) error {
	var err error
	for i, dir := range s.places() {
		if err = os.MkdirAll(dir, 0o700); err == nil {
			err = writeJSON(filepath.Join(dir, stateFile), st)
		}
		if err == nil {
			if i == 0 && s.spare != "" {
				_ = os.Remove(filepath.Join(s.spare, stateFile))
			}
			return nil
		}
	}
	return err
}

func (s store) lock() (func(), error) {
	var err error
	for _, dir := range s.places() {
		var unlock func()
		_ = os.MkdirAll(dir, 0o700)
		if unlock, err = lock(dir); err == nil || errors.Is(err, errBusy) {
			return unlock, err
		}
	}
	return nil, err
}

func runOnce(where store, role string, out outside, now time.Time, logger *log.Logger) error {
	unlock, err := where.lock()
	if err != nil {
		return err
	}
	defer unlock()
	a := &alarm{out: out, king: role, now: now, log: logger, st: where.load(now, logger)}
	if a.st == nil {
		logger.Print("there is no memory of earlier calls")
		a.st = &state{Call: call{Begun: now, Tries: 2, Settled: true}}
		a.tell("I have lost my memory, and it may have held a call to Gluck. I call him not before " + a.clock(now.Add(callApart)) + ".")
	}
	a.st.Schema = stateVersion
	a.save = func() error { return where.save(a.st) }
	held, err := readHold(where.dir, now)
	if err != nil {
		logger.Printf("the hold is ignored: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	return a.run(ctx, held)
}

func begin(dir string, stdout io.Writer) error {
	st, err := readState(dir)
	if err != nil {
		return err
	}
	if st != nil {
		fmt.Fprintln(stdout, "there is a memory already; I leave it")
		return nil
	}
	if err := (store{dir: dir}).save(&state{Schema: stateVersion}); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "begun with an empty memory")
	return nil
}

func readState(dir string) (*state, error) {
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st := &state{}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, err
	}
	if st.Schema != stateVersion {
		return nil, fmt.Errorf("schema %d", st.Schema)
	}
	return st, nil
}

func readHold(dir string, now time.Time) (*hold, error) {
	raw, err := os.ReadFile(filepath.Join(dir, holdFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h hold
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	if err := h.valid(now); err != nil {
		return nil, err
	}
	return &h, nil
}

func writeHold(dir string, h hold, now time.Time, stdout io.Writer) error {
	h.From, h.Until = h.From.Round(time.Second), h.Until.Round(time.Second)
	if err := h.valid(now); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if old, _ := readHold(dir, now); old != nil && now.Before(old.Until) {
		return fmt.Errorf("%s holds it until %s: %s", old.By, clockTime(old.Until, now), old.Why)
	}
	if err := writeJSON(filepath.Join(dir, holdFile), h); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "the alarm is silent until %s\n", clockTime(h.Until, now))
	return nil
}

func showStatus(dir string, now time.Time, stdout, stderr io.Writer) int {
	st, err := readState(dir)
	if err != nil || st == nil || st.LastRun.IsZero() {
		fmt.Fprintln(stderr, "no run has left a readable state")
		return exitFault
	}
	code := exitClean
	fmt.Fprintf(stdout, "last run %s\n", clockTime(st.LastRun, now))
	if now.Sub(st.LastRun) > missedRuns {
		fmt.Fprintln(stdout, "SILENT: no run in the last fifteen minutes")
		code = exitFault
	}
	if e := st.Episode; e != nil {
		fmt.Fprintf(stdout, "OPEN since %s: the seat failover %s\n", clockTime(e.Since, now), e.Trouble)
		code = exitFault
	}
	if next := st.Call.Begun.Add(callApart); now.Before(next) {
		fmt.Fprintf(stdout, "no Telegram before %s: the last was, or may have been, at %s\n", clockTime(next, now), clockTime(st.Call.Begun, now))
	}
	if h := st.Hold; h != nil {
		fmt.Fprintf(stdout, "hold by %s until %s: %s\n", h.By, clockTime(h.Until, now), h.Why)
	}
	if st.Probe.Fault != "" {
		fmt.Fprintln(stdout, "NO WAY TO GLUCK:", st.Probe.Fault)
		code = exitFault
	} else if !st.Probe.Good.IsZero() {
		fmt.Fprintf(stdout, "the way to Gluck was proven at %s\n", clockTime(st.Probe.Good, now))
	}
	return code
}

func defaultState() string {
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return programName
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, programName)
}

func lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errBusy
	}
	return func() { f.Close() }, nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(raw, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
