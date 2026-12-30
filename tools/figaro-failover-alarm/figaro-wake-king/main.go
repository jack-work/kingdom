package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"figaro-failover-alarm/king"
)

const (
	programName = "wake-king"
	kept        = "Nothing written is lost."
	refusal     = `wake-king is for a person at a shell of his own, and this shell belongs to a figaro.
If you are a person, open a new ssh login and run it there.
If you are a figaro, tell the Edge or the Backend Lead that the King does not answer.
`
)

type wake struct {
	fig     king.Figaro
	role    string
	routes  []string
	tell    []string
	pause   time.Duration
	out     io.Writer
	unit    func(ctx context.Context) string
	restart func(ctx context.Context) error
}

type names struct{ figaro, systemctl string }

func main() { os.Exit(cli(os.Args[1:], names{"figaro", "systemctl"}, os.Stdout)) }

func cli(args []string, call names, out io.Writer) int {
	for _, name := range []string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER"} {
		if os.Getenv(name) != "" {
			fmt.Fprint(out, refusal)
			return 2
		}
	}
	flags := flag.NewFlagSet(programName, flag.ContinueOnError)
	flags.SetOutput(out)
	role := flags.String("king", "", "the King's role form")
	routes := flags.String("routes", "", "outfits to ask, in order")
	tell := flags.String("tell", "", "role forms that hear it when nobody is King")
	pause := flags.Duration("pause", 2*time.Second, "between two looks")
	limit := flags.Duration("limit", 20*time.Second, "for one call of figaro")
	if flags.Parse(args) != nil || *role == "" || *routes == "" || flags.NArg() > 0 {
		fmt.Fprintln(out, "wake-king is not set up right on this machine. "+kept)
		return 2
	}
	unlock, err := lock()
	if err != nil {
		fmt.Fprintln(out, "wake-king runs already. Wait until it has said its last word.")
		return 1
	}
	defer unlock()
	w := &wake{
		fig:  king.Figaro{Bin: call.figaro, Caller: programName, Limit: *limit},
		role: *role, routes: list(*routes), tell: list(*tell), pause: *pause, out: out,
		unit: func(ctx context.Context) string {
			said, _ := king.Run(ctx, 20*time.Second, programName, "", call.systemctl, "--user", "is-active", "figaro")
			return strings.TrimSpace(string(said))
		},
		restart: func(ctx context.Context) error {
			_, err := king.Run(ctx, 3*time.Minute, programName, "", call.systemctl, "--user", "restart", "figaro")
			return err
		},
	}
	return w.run(context.Background())
}

func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' })
}

func lock() (func(), error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	f, err := os.OpenFile(filepath.Join(dir, "wake-king.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}, nil
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("it runs already")
	}
	return func() { f.Close() }, nil
}

func (w *wake) say(format string, args ...any) { fmt.Fprintf(w.out, format+"\n", args...) }

func (w *wake) soon(ctx context.Context, looks int, there func() bool) bool {
	until := time.Now().Add(time.Duration(looks) * w.pause)
	for !there() {
		if time.Now().After(until) {
			return false
		}
		time.Sleep(w.pause)
	}
	return true
}

func (w *wake) run(ctx context.Context) int {
	if !w.up(ctx) {
		return 1
	}
	holder, ok := w.holder(ctx)
	if !ok {
		return 1
	}
	if holder == "" {
		return w.vacant(ctx)
	}
	var b king.Board
	var err error
	if !w.soon(ctx, 3, func() bool { b, err = w.fig.Board(ctx, holder); return err == nil }) {
		w.say("I cannot read how he is, so I leave him where he is and only write to him.")
		return w.write(ctx, holder, "I did not move him.")
	}
	moved, ok := w.place(ctx, b)
	if !ok {
		return 1
	}
	return w.write(ctx, holder, moved)
}

func (w *wake) up(ctx context.Context) bool {
	answers := func() bool { _, err := w.fig.Holder(ctx, w.role); return err == nil }
	w.say("I ask figaro. That takes a minute at most.")
	if w.soon(ctx, 3, answers) {
		return true
	}
	switch state := w.unit(ctx); state {
	case "activating", "reloading", "deactivating":
		w.say("figaro is just starting. I wait up to five minutes.")
		if w.soon(ctx, 150, answers) {
			return true
		}
		w.say("It is not ready yet. %s\nRun wake-king again in ten minutes.", kept)
	case "inactive", "failed":
		w.say("figaro is down. I start it, up to five minutes.")
		if err := w.restart(ctx); err == nil && w.soon(ctx, 90, answers) {
			return true
		}
		w.say("It does not come up. %s\nRun wake-king again in ten minutes. If it says this again, leave it until you are at Merlin.", kept)
	default:
		w.say("figaro runs, but it is slow. I wait up to five minutes.")
		if w.soon(ctx, 150, answers) {
			return true
		}
		w.say("It still does not answer. I do not restart it, because that would cut off all work in progress. %s\nRun wake-king again in ten minutes.", kept)
	}
	return false
}

func (w *wake) holder(ctx context.Context) (string, bool) {
	var id string
	var err error
	if w.soon(ctx, 3, func() bool { id, err = w.fig.Holder(ctx, w.role); return err == nil }) {
		return id, true
	}
	w.say("I cannot read who leads them. %s\nRun wake-king again in a few minutes.", kept)
	return "", false
}

func (w *wake) vacant(ctx context.Context) int {
	told := 0
	for _, role := range w.tell {
		id, err := w.fig.Holder(ctx, role)
		if err == nil && id != "" && w.fig.Send(ctx, id, "Gluck ran wake-king and found that nobody holds the King's role. Please seat a King now, or see that it is done.") == nil {
			told++
		}
	}
	if told > 0 {
		w.say("Nobody leads them at the moment. I have asked %d of the others to put somebody there.\nIf you hear nothing in half an hour, run wake-king again.", told)
		return 1
	}
	w.say("Nobody leads them at the moment, and I reached none of the others. %s\nRun wake-king again in ten minutes.", kept)
	return 1
}

var routeInReason = regexp.MustCompile(`\A(?:no credential available; first strategy error: )?([a-z0-9][a-z0-9-]*): `)

func failedOn(b king.Board) string {
	if b.Failed == nil {
		return ""
	}
	named := routeInReason.FindStringSubmatch(b.Failed.Reason)
	switch {
	case named == nil:
		return b.Provider
	case named[1] == "anthropic" && b.Provider != "anthropic":
		return "rou2"
	}
	return named[1]
}

type reply struct {
	asked    bool
	answers  bool
	provider string
	model    string
	category string
	reason   string
}

func (w *wake) place(ctx context.Context, b king.Board) (string, bool) {
	failed := failedOn(b)
	var silent []reply
	if failed != b.Provider {
		w.say("I ask the model he runs on, %s on %s, for one word. Up to 90 seconds.", b.Model, b.Provider)
		own := w.ask(ctx, w.routes[0], &b)
		if own.answers {
			w.say("It answers. He stays there.")
			return "I did not move him.", true
		}
		if !own.asked {
			w.say("I could not ask it, so I leave him there and only write to him.")
			return "I did not move him.", true
		}
		w.say("It does not answer.")
		silent = append(silent, reply{provider: b.Provider, category: own.category, reason: own.reason})
	}
	again := ""
	for _, outfit := range w.routes {
		w.say("I ask %s for one word. Up to 90 seconds.", outfit)
		r := w.ask(ctx, outfit, nil)
		switch {
		case !r.asked:
			w.say("I could not ask it.")
		case !r.answers:
			w.say("It does not answer.")
			silent = append(silent, r)
		case r.provider == b.Provider && r.model == b.Model && failed != b.Provider:
			w.say("It answers now. He stays there.")
			return "I did not move him.", true
		case r.provider == failed:
			w.say("It answers, but it is where he failed. I look for another.")
			again = outfit
		default:
			w.say("It answers.")
			if err := w.reroute(ctx, outfit); err != nil {
				w.say("I could not move him to it. I write to him all the same.")
				return "I did not move him.", true
			}
			w.say("The King now runs on %s.", outfit)
			return "I had moved him to " + outfit + ".", true
		}
	}
	if again != "" && failed == b.Provider {
		w.say("No other answers, and that one works again. He stays with it.")
		return "I did not move him.", true
	}
	if again != "" {
		w.say("No other answers, and that one works again. I move him back to it.")
		if w.reroute(ctx, again) == nil {
			return "I had moved him to " + again + ".", true
		}
		return "I did not move him.", true
	}
	w.nothingAnswers(silent)
	return "", false
}

func (w *wake) reroute(ctx context.Context, outfit string) error {
	_, err := w.fig.Ask(ctx, "reroute", "--id", w.role, "-O", outfit)
	return err
}

var spent = regexp.MustCompile(`\(402\)\z|, status 402\)|quota is spent|=plan_rejected`)

func (w *wake) nothingAnswers(silent []reply) {
	w.say("No model answers. %s", kept)
	var advice []string
	for _, r := range silent {
		line := ""
		switch {
		case r.provider == "":
		case r.category == "auth":
			line = "Sign in again: figaro provider login " + r.provider
		case r.category == "rate_limited" || spent.MatchString(r.reason):
			line = r.provider + " is at its limit. That ends by itself."
		default:
			line = r.provider + " gave no answer. If it asks for a sign-in: figaro provider login " + r.provider
		}
		if line != "" && !strings.Contains(strings.Join(advice, "\n"), line) {
			advice = append(advice, line)
		}
	}
	if len(advice) == 0 {
		w.say("figaro could not even ask one. Run wake-king again in ten minutes.")
		return
	}
	w.say("%s\nThen run wake-king again.", strings.Join(advice, "\n"))
}

func routeOf(b *king.Board) (set, without string) {
	set = fmt.Sprintf("system.ttl=15m,system.provider=%q,system.model=%q", b.Provider, b.Model)
	var absent []string
	for _, key := range []struct {
		name  string
		value json.RawMessage
	}{{"system.thinking_effort", b.Effort}, {"system.thinking_budget", b.Budget}} {
		if len(key.value) == 0 || string(key.value) == "null" {
			absent = append(absent, key.name)
			continue
		}
		set += "," + key.name + "=" + string(key.value)
	}
	return set, strings.Join(absent, ",")
}

func (w *wake) born(ctx context.Context, args []string) string {
	for range 2 {
		raw, err := w.fig.Ask(ctx, args...)
		var born struct {
			ID string `json:"aria_id"`
		}
		if err == nil && json.Unmarshal(raw, &born) == nil && born.ID != "" {
			return born.ID
		}
		time.Sleep(w.pause)
	}
	return ""
}

func (w *wake) ask(ctx context.Context, outfit string, his *king.Board) reply {
	args := []string{"new", "-f", "-j", "-O", outfit, "-S", "system.ttl=15m"}
	var r reply
	if his != nil {
		set, without := routeOf(his)
		args[len(args)-1] = set
		if without != "" {
			args = append(args, "-D", without)
		}
		r.provider, r.model = his.Provider, his.Model
	}
	id := w.born(ctx, append(args, "--", "Reply with the one word: ready"))
	if id == "" {
		return r
	}
	r.asked = true
	defer w.fig.Ask(ctx, "kill", id)
	w.soon(ctx, 45, func() bool {
		b, err := w.fig.Board(ctx, id)
		if err != nil {
			return false
		}
		r.provider, r.model = b.Provider, b.Model
		if b.Failed != nil {
			r.category, r.reason = b.Failed.Category, b.Failed.Reason
			return true
		}
		turns, err := w.fig.Ask(ctx, "show", id, "-n", "1", "-j")
		if err == nil {
			r.answers, _ = king.EndedWell(turns)
		}
		return r.answers
	})
	return r
}

func (w *wake) write(ctx context.Context, holder, moved string) int {
	key := fmt.Sprintf("wk-%d-%d", time.Now().Unix(), os.Getpid())
	text := "Gluck ran wake-king, because the failover alarm called him. Look at your route first. Check what was half done before you repeat anything, then go on. [" + key + "]"
	known := true
	if !w.soon(ctx, 3, func() bool {
		if w.fig.Send(ctx, holder, text) == nil {
			return true
		}
		landed, err := w.fig.Landed(ctx, holder, key)
		known = err == nil
		return landed
	}) {
		if known {
			w.say("%s My message did not reach him. %s\nRun wake-king again in a few minutes.", moved, kept)
		} else {
			w.say("%s I do not know whether my message reached him. %s\nRun wake-king again in a few minutes.", moved, kept)
		}
		return 1
	}
	w.say("I have written to him. I wait up to two minutes for his answer.")
	var last king.Reading
	var refusedAgain, seen bool
	w.soon(ctx, 60, func() bool {
		read, err := w.fig.Listen(ctx, holder, key)
		if seen = err == nil; !seen {
			return false
		}
		last = read
		if read.State == king.Silent {
			b, err := w.fig.Board(ctx, holder)
			refusedAgain = err == nil && b.Failed != nil
		}
		return read.State == king.Answered || refusedAgain
	})
	switch {
	case !seen:
		w.say("I cannot see whether he has begun. %s\nIf you hear nothing from him in half an hour, run wake-king again.", kept)
		return 1
	case last.State == king.Answered:
		w.say("He is working again. Nothing more to do.")
		return 0
	case refusedAgain:
		w.say("He still cannot work: his model refused him again. %s\nRun wake-king again in ten minutes.", kept)
		return 1
	case last.State == king.Busy && last.Found:
		w.say("He has your message and has begun.\nIf you hear nothing from him in half an hour, run wake-king again.")
		return 0
	case last.State == king.Busy:
		w.say("He is in the middle of a piece of work and reads your message after it.\nIf you hear nothing from him in half an hour, run wake-king again.")
		return 0
	case last.State == king.Silent:
		w.say("He has your message, but his turn broke off. %s\nRun wake-king again in ten minutes.", kept)
		return 1
	}
	w.say("He has not begun yet. %s\nIf you hear nothing from him in half an hour, run wake-king again.", kept)
	return 1
}
