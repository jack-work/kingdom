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
	"slices"
	"strings"
	"time"
)

const (
	exitClean  = 0
	exitFault  = 1
	exitUsage  = 2
	stateName  = "figaro-seat-failover"
	runTimeout = 4 * time.Minute
	silentPast = 10 * time.Minute
)

var (
	exactFormID = regexp.MustCompile(`\A@([0-9a-f]{8}|[0-9a-f]{32})\z`)
	fullID      = regexp.MustCompile(`\A[0-9a-f]{32}\z`)
)

const usage = `Usage: figaro-seat-failover run --seats <file> [--act] [--texts <names>] [--second-try=false] [--state <dir>]
       figaro-seat-failover status [-j] [--state <dir>]
       figaro-seat-failover pause [--state <dir>] [<why>]
       figaro-seat-failover resume [--state <dir>]

Moves a role seat whose last turn died of quota or sign-in to the first route that answers, once, and never back.
  run      one check of every seat; the timer calls it. Without --act it is a shadow:
           it moves nobody, and sends only what an act run left.
           By hand, start the unit: systemctl --user start figaro-seat-failover. Run from a figaro's shell this
           program is that figaro, not the owner, and figaro 0.105.0 refuses its moves.
  status   what the last run saw; exit 1 if it is silent, faulty or paused, if a dead seat cannot be moved, or if a line has waited ten minutes.
  pause    stop acting at once, also in a run that is under way. Lines wait too.
  resume   act again.
Exit 0 fine, 1 fault, 2 usage. A line that waits for its reader is no fault of a run: status shows it.
`

func main() { os.Exit(run(os.Args[1:], "figaro", os.Stdout, os.Stderr)) }

func run(args []string, figaro string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	verb, args := args[0], args[1:]
	if slices.Contains([]string{"-h", "--help", "help"}, verb) {
		fmt.Fprint(stdout, usage)
		return exitClean
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := fs.String("state", defaultState(), "")
	var seats, texts *string
	var act, second, asJSON *bool
	switch verb {
	case "run":
		seats = fs.String("seats", "", "")
		texts = fs.String("texts", strings.Join(textNames(), ","), "")
		act = fs.Bool("act", false, "")
		second = fs.Bool("second-try", true, "")
	case "status":
		asJSON = fs.Bool("j", false, "")
	case "pause", "resume":
	default:
		fmt.Fprintf(stderr, "figaro-seat-failover: no verb %q\n%s", verb, usage)
		return exitUsage
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitClean
		}
		return exitUsage
	}
	if fs.NArg() > 0 && verb != "pause" {
		fmt.Fprintf(stderr, "figaro-seat-failover: unexpected argument %q\n", fs.Arg(0))
		return exitUsage
	}
	switch verb {
	case "status":
		return showStatus(*dir, *asJSON, time.Now(), stdout, stderr)
	case "pause":
		return pause(*dir, strings.Join(fs.Args(), " "), stdout, stderr)
	case "resume":
		return resume(*dir, stdout, stderr)
	}
	names := strings.FieldsFunc(*texts, func(r rune) bool { return r == ',' })
	if err := checkTextNames(names); err != nil {
		fmt.Fprintf(stderr, "figaro-seat-failover: --texts: %v\n", err)
		return exitUsage
	}
	logger := log.New(stderr, "figaro-seat-failover: ", 0)
	cfg, err := loadConfig(*seats)
	if err != nil {
		logger.Print(err)
		return exitFault
	}
	return runOnce(cfg, options{act: *act, ask: *second, texts: names}, *dir, cli{bin: figaro}, time.Now, logger)
}

func runOnce(cfg config, opt options, dir string, fig figaro, now func() time.Time, logger *log.Logger) int {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logger.Print(err)
		return exitFault
	}
	unlock, err := lock(dir)
	if errors.Is(err, errBusy) {
		logger.Print(err)
		return exitClean
	}
	if err != nil {
		logger.Print(err)
		return exitFault
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	w := &watcher{fig: fig, dir: dir, cfg: cfg, opt: opt, now: now, log: logger}
	if !w.tick(ctx) {
		return exitFault
	}
	return exitClean
}

func loadConfig(path string) (config, error) {
	var c config
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("seats: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("seats %s: %w", path, err)
	}
	if len(c.Routes) == 0 || slices.Contains(c.Routes, "") || len(c.Seats) == 0 {
		return c, fmt.Errorf("seats %s: routes and seats are required", path)
	}
	seen := map[string]bool{}
	for _, s := range c.Seats {
		if s.Name == "" || !exactFormID.MatchString(s.Form) || seen[s.Form] {
			return c, fmt.Errorf("seats %s: seat %q with form %q has no name, no exact form id, or is listed twice", path, s.Name, s.Form)
		}
		seen[s.Form] = true
		for _, t := range s.Tell {
			if !exactFormID.MatchString(t) {
				return c, fmt.Errorf("seats %s: %s tells %q, which is no exact form id", path, s.Name, t)
			}
		}
	}
	for _, r := range c.Second {
		if !exactFormID.MatchString(r) || r == c.King {
			return c, fmt.Errorf("seats %s: second reader %q is no exact form id, or is the King", path, r)
		}
	}
	if c.Alarm != "" && !filepath.IsAbs(c.Alarm) {
		return c, fmt.Errorf("seats %s: the alarm's state %q is no absolute path", path, c.Alarm)
	}
	if c.Seats[0].Form != c.King {
		return c, fmt.Errorf("seats %s: the King's seat %q must come first", path, c.King)
	}
	return c, nil
}

func defaultState() string {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, stateName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return stateName
	}
	return filepath.Join(home, ".local", "state", stateName)
}

func pause(dir, why string, stdout, stderr io.Writer) int {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(stderr, "figaro-seat-failover:", err)
		return exitFault
	}
	if err := os.WriteFile(filepath.Join(dir, pausedFile), []byte(why), 0o600); err != nil {
		fmt.Fprintln(stderr, "figaro-seat-failover:", err)
		return exitFault
	}
	fmt.Fprintln(stdout, "paused: no seat is moved and no line is sent until `figaro-seat-failover resume`")
	return exitClean
}

func resume(dir string, stdout, stderr io.Writer) int {
	err := os.Remove(filepath.Join(dir, pausedFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(stderr, "figaro-seat-failover:", err)
		return exitFault
	}
	fmt.Fprintln(stdout, "not paused: the next run acts in the mode the kingdom set")
	return exitClean
}

func readStatus(dir string) (status, error) {
	var st status
	raw, err := os.ReadFile(filepath.Join(dir, statusFile))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(raw, &st)
}

func showStatus(dir string, asJSON bool, now time.Time, stdout, stderr io.Writer) int {
	st, err := readStatus(dir)
	if err != nil {
		fmt.Fprintln(stderr, "figaro-seat-failover: no run has left a status:", err)
		return exitFault
	}
	since, why, paused := pausedSince(dir)
	st.Paused = paused
	silent := now.Sub(st.CleanAt) > silentPast || st.CleanAt.Sub(now) > silentPast
	stuck := st.LinesWaiting > 0 && now.Sub(st.OldestLine) > silentPast
	code := exitClean
	if silent || paused || stuck || st.Fault != "" || !st.Stranded.IsZero() {
		code = exitFault
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
		return code
	}
	fmt.Fprintf(stdout, "mode %s, last run %s, last clean run %s\n", st.Mode, stamp(st.AttemptedAt), stamp(st.CleanAt))
	if silent {
		fmt.Fprintln(stdout, "SILENT: no clean run in the last ten minutes")
	}
	if paused {
		fmt.Fprintf(stdout, "PAUSED since %s %s\n", stamp(since), why)
	}
	if st.Fault != "" {
		fmt.Fprintln(stdout, "FAULT:", st.Fault)
	}
	if !st.Stranded.IsZero() {
		fmt.Fprintln(stdout, "STRANDED: a dead seat could not be moved since", stamp(st.Stranded))
	}
	if now.Before(st.HoldUntil) {
		fmt.Fprintln(stdout, "no moves before", stamp(st.HoldUntil), "because the ledger was new or lost")
	}
	fmt.Fprintf(stdout, "moves in the last hour: %d of %d; lines waiting: %d\n", st.MovesInHour, capMoves, st.LinesWaiting)
	if st.LinesWaiting > 0 {
		fmt.Fprintln(stdout, "the oldest line waits since", stamp(st.OldestLine))
	}
	for _, d := range st.Dropped {
		fmt.Fprintf(stdout, "dropped a line to %s at %s: %s\n", d.To, stamp(d.At), d.Why)
	}
	for _, s := range st.Seats {
		fmt.Fprintf(stdout, "  %-20s %-8s %-36s %s\n", s.Name, short(s.Aria), s.Provider+"/"+s.Model, s.Verdict)
	}
	return code
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
