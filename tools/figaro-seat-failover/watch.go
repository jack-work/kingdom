package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	capMoves      = 13
	capWindow     = time.Hour
	tooOld        = 2 * time.Hour
	burst         = 2 * time.Minute
	answerWithin  = 10 * time.Minute
	secondWithin  = 30 * time.Minute
	rerouteTries  = 3
	lostHold      = time.Hour
	copyAfter     = 10 * time.Minute
	clockSlack    = time.Minute
	alarmStale    = 10 * time.Minute
	askRoutesPast = 10 * time.Minute
	alarmPatience = 20 * time.Minute
	statusVersion = 1
)

type seat struct {
	Name  string   `json:"name"`
	Form  string   `json:"form"`
	Quiet bool     `json:"quiet,omitempty"`
	Tell  []string `json:"tell,omitempty"`
}

type config struct {
	King   string   `json:"king"`
	Routes []string `json:"routes"`
	Seats  []seat   `json:"seats"`

	Second []string `json:"second_readers,omitempty"`
	Alarm  string   `json:"alarm_state,omitempty"`
}

type options struct {
	act   bool
	ask   bool
	texts []string
}

type seatStatus struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	Aria     string `json:"aria,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Verdict  string `json:"verdict"`
}

type status struct {
	Schema       int          `json:"schema"`
	Mode         string       `json:"mode"`
	AttemptedAt  time.Time    `json:"attempted_at"`
	CleanAt      time.Time    `json:"clean_at,omitzero"`
	Fault        string       `json:"fault,omitempty"`
	Paused       bool         `json:"paused"`
	HoldUntil    time.Time    `json:"hold_until,omitzero"`
	MovesInHour  int          `json:"moves_in_hour"`
	Stranded     time.Time    `json:"stranded_since,omitzero"`
	LinesWaiting int          `json:"lines_waiting"`
	OldestLine   time.Time    `json:"oldest_line_at,omitzero"`
	Dropped      []dropped    `json:"dropped_lines,omitempty"`
	Seats        []seatStatus `json:"seats"`
}

type watcher struct {
	fig  figaro
	dir  string
	cfg  config
	opt  options
	now  func() time.Time
	log  *log.Logger
	led  *ledger
	dead map[string]bool
	flaw string

	judged   map[string]string
	answers  []answer
	stranded bool
}

type view struct {
	seat   seat
	holder aria
	board  board
}

func (v view) key() string { return failureKey(v.holder.ID, *v.board.Failure) }

func failureKey(aria string, f failure) string { return fmt.Sprintf("%s/%d/%d", aria, f.At, f.Turn) }

func (v view) about(provider string) *subject {
	return &subject{Role: v.seat.Form, Aria: v.holder.ID, Failure: v.key(), Provider: provider}
}

func (v view) failedAt() time.Time { return time.UnixMilli(v.board.Failure.At) }

func (w *watcher) fault(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if w.flaw == "" {
		w.flaw = text
	}
	w.log.Print(text)
}

func (w *watcher) save() error {
	if err := writeJSON(filepath.Join(w.dir, ledgerFile), w.led); err != nil {
		w.fault("the ledger cannot be written: %v", err)
		return err
	}
	return nil
}

func (w *watcher) paused() bool {
	_, _, paused := pausedSince(w.dir)
	return paused
}

func (w *watcher) mode() string {
	if w.opt.act {
		return "act"
	}
	return "shadow"
}

func (w *watcher) tick(ctx context.Context) bool {
	now := w.now()
	st := status{Schema: statusVersion, Mode: w.mode(), AttemptedAt: now, Paused: w.paused()}
	prev, _ := readStatus(w.dir)
	if err := w.run(ctx, now, &st); err != nil {
		w.fault("%v", err)
		st.HoldUntil, st.MovesInHour, st.LinesWaiting, st.OldestLine, st.Seats, st.Stranded = prev.HoldUntil, prev.MovesInHour, prev.LinesWaiting, prev.OldestLine, prev.Seats, prev.Stranded
	}
	st.Fault, st.CleanAt = w.flaw, prev.CleanAt
	if w.flaw == "" {
		st.CleanAt = now
	}
	if err := writeJSON(filepath.Join(w.dir, statusFile), st); err != nil {
		w.fault("status: %v", err)
	}
	return w.flaw == ""
}

func (w *watcher) run(ctx context.Context, now time.Time, st *status) error {
	arias, err := w.fig.Arias(ctx)
	if err != nil {
		return err
	}
	if err := w.openLedger(now); err != nil {
		return err
	}
	w.dead, w.judged = map[string]bool{}, map[string]string{}
	for _, s := range w.cfg.Seats {
		st.Seats = append(st.Seats, w.visit(ctx, s, arias))
	}
	w.noteStranded(now)
	w.watchAlarm(now)
	w.writeReport(now)
	if w.save() == nil {
		w.deliver(ctx)
	}
	if w.copyLateLines(now) && w.save() == nil {
		w.deliver(ctx)
	}
	st.Dropped = w.led.Dropped
	st.Paused = w.paused()
	st.HoldUntil = w.led.HoldUntil
	st.Stranded = w.led.Stranded
	st.MovesInHour = w.led.movesWithin(now, capWindow)
	st.LinesWaiting = len(w.led.Lines)
	if len(w.led.Lines) > 0 {
		st.OldestLine = w.led.Lines[0].At
	}
	return nil
}

func (w *watcher) openLedger(now time.Time) error {
	led, err := loadLedger(w.dir)
	switch {
	case errors.Is(err, errBadLedger):
		if err := setAsideLedger(w.dir, now); err != nil {
			return err
		}
	case err != nil && !errors.Is(err, errNoLedger):
		return err
	}
	w.led = led
	if err != nil {
		led.HoldUntil = now.Add(lostHold)
		w.log.Printf("%v: how many moves the last hour had is unknown, so none before %s", err, clockTime(led.HoldUntil))
		if w.opt.act {
			led.Reports = append(led.Reports, report{Note: fmt.Sprintf("%v, so I do not know how many seats I moved in the last hour. I move none before %s.", err, clockTime(led.HoldUntil))})
		}
	}
	if latest := now.Add(lostHold); led.HoldUntil.After(latest) {
		led.HoldUntil = latest
	}
	led.movesWithin(now, capWindow)
	led.forgetOld(now)
	return nil
}

func (w *watcher) noteStranded(now time.Time) {
	switch {
	case !w.stranded && w.flaw != "":
	case !w.stranded || !w.opt.act:
		w.led.Stranded, w.led.AskedRoutes = time.Time{}, time.Time{}
	case w.led.Stranded.IsZero():
		w.led.Stranded = now
	}
}

func (w *watcher) watchAlarm(now time.Time) {
	const key = "alarm"
	if w.cfg.Alarm == "" {
		return
	}
	var alarm struct {
		LastRun time.Time `json:"last_run"`
	}
	raw, err := os.ReadFile(w.cfg.Alarm)
	if err == nil {
		err = json.Unmarshal(raw, &alarm)
	}
	if age := now.Sub(alarm.LastRun); err == nil && age <= alarmStale && age >= -clockSlack {
		delete(w.led.Entries, key)
		return
	}
	e := w.led.Entries[key]
	if e == nil || e.Shadow && w.opt.act {
		e = &entry{Step: stepSeen, Failed: now, At: now, Shadow: !w.opt.act}
		w.led.Entries[key] = e
	}
	if e.Step == stepSeen && now.Sub(e.At) >= alarmPatience && !w.paused() {
		e.Step = stepTold
		w.tell(report{Seat: "The failover alarm", Note: "has not run for half an hour. If I fall silent now, nobody hears it: systemctl --user status figaro-failover-alarm.timer."})
	}
}

func (w *watcher) holdsQuietSeat(ctx context.Context, id, visited string) (tell []string, quiet bool, unread error) {
	for _, s := range w.cfg.Seats {
		if !s.Quiet {
			continue
		}
		holder := id
		if s.Form != visited {
			var err error
			holder, err = w.fig.Holder(ctx, s.Form)
			if err == nil && holder != "" && !fullID.MatchString(holder) {
				err = errors.New("its target-aria is no full figaro id")
			}
			if err != nil {
				unread = fmt.Errorf("whether %s holds the seat of %s: %w", short(id), s.Name, err)
				continue
			}
		}
		if holder == id {
			quiet, tell = true, append(tell, s.Tell...)
		}
	}
	return tell, quiet, unread
}

func (w *watcher) visit(ctx context.Context, s seat, arias map[string]aria) seatStatus {
	out := seatStatus{Name: s.Name, Role: s.Form}
	w.dead[s.Form] = true
	id, err := w.fig.Holder(ctx, s.Form)
	if err != nil {
		w.fault("%s: %v", s.Name, err)
		out.Verdict = "unread: " + err.Error()
		return out
	}
	out.Aria = id
	if id != "" && !fullID.MatchString(id) {
		out.Aria, out.Verdict = "", w.tellUnclearHolder(s, id)
		return out
	}
	holder := arias[id]
	if !living(holder) {
		out.Verdict = "no living holder, skipped"
		return out
	}
	if holder.CreatedAt == 0 {
		w.fault("%s: figaro does not say when %s was born", s.Name, short(id))
		out.Verdict = "unread: its birth is unknown"
		return out
	}
	b, err := w.fig.Board(ctx, id)
	if err != nil {
		w.fault("%s: %v", s.Name, err)
		out.Verdict = "unread: " + err.Error()
		if refused := refusal(""); errors.As(err, &refused) {
			w.tellUnwatched(s, id, refused)
		}
		return out
	}
	out.Provider, out.Model = b.Provider, b.Model
	if first, twice := w.judged[id]; twice {
		out.Verdict = "the same figaro as " + first
		for _, o := range w.cfg.Seats {
			if o.Name == first {
				w.dead[s.Form] = w.dead[o.Form]
			}
		}
		return out
	}
	w.judged[id] = s.Name
	v := view{seat: s, holder: holder, board: b}
	out.Verdict = w.judge(ctx, v)
	if m := w.led.Entries[keyOf(v)]; m != nil && m.Step == stepMoved && !m.Shadow {
		out.Provider, out.Model, _ = strings.Cut(m.To, "/")
	}
	return out
}

func keyOf(v view) string {
	if v.board.Failure == nil {
		return ""
	}
	return v.key()
}

func (w *watcher) isDead(v view) bool {
	f := v.board.Failure
	if f == nil || f.At < v.holder.CreatedAt || !looksLikeQuotaOrSignIn(*f) || refusedElsewhere(*f, v.board.Provider) {
		return false
	}
	e := w.led.Entries[v.key()]
	if e != nil && !e.Shadow && e.Step == stepStranded {
		return true
	}
	moved := e != nil && !e.Shadow && e.Step == stepMoved
	return !moved && w.now().Sub(v.failedAt()) <= tooOld
}

func (w *watcher) judge(ctx context.Context, v view) string {
	now := w.now()
	w.dead[v.seat.Form] = w.isDead(v)
	m := w.led.open(v.holder.ID, false, stepMoving)
	if late := w.led.Entries[keyOf(v)]; m == nil && late != nil && late.Step == stepFailed && !late.Shadow {
		m = late
	}
	if m != nil && m.To == v.board.route() {
		done, err := w.finish(ctx, v, m)
		if err != nil {
			return "unread: " + err.Error()
		}
		if done {
			return "moved by an earlier run"
		}
	}
	if e := w.led.Entries[keyOf(v)]; !w.opt.act && e != nil && !e.Shadow {
		return "left from an act run: " + string(e.Step)
	}
	if v.board.Failure == nil {
		w.led.close(v.holder.ID, now)
		return "well"
	}
	if v.board.Failure.At < v.holder.CreatedAt {
		return "well: the failure is its parent's"
	}
	if v.failedAt().Sub(now) > clockSlack {
		w.fault("%s: the failure of %s lies in the future", v.seat.Name, short(v.holder.ID))
		w.tellUnwatched(v.seat, v.holder.ID, "its failure lies in the future")
		return "unread: its failure lies in the future"
	}
	key := v.key()
	e := w.led.Entries[key]
	if m != nil && m != e && m.Step == stepMoving && w.opt.act {
		m.Step, m.At, m.To = stepClosed, now, ""
	}
	if e != nil && e.Shadow && w.opt.act {
		delete(w.led.Entries, key)
		e = nil
	}
	old := now.Sub(v.failedAt()) > tooOld && (e == nil || e.Step != stepStranded)
	if e != nil && slices.Contains([]step{stepMoved, stepFailed, stepTold, stepClosed}, e.Step) {
		return "handled: " + string(e.Step)
	}
	if refusedElsewhere(*v.board.Failure, v.board.Provider) {
		return "on another route since the failure"
	}
	c, known := causeOf(*v.board.Failure, v.board.Provider, v.board.Model, w.opt.texts)
	if v.holder.State != "idle" && v.holder.State != "dormant" {
		return "in a turn, judged when it ends"
	}
	switch {
	case !known && !looksLikeQuotaOrSignIn(*v.board.Failure):
		if asked := w.led.open(v.holder.ID, !w.opt.act, stepAsked); asked != nil && !old && !w.paused() {
			asked.Step, asked.At = stepClosed, now
			return w.tellOnce(v, "failed again after I asked it to go on, this time not for quota or sign-in. I do not move it.")
		}
		moved := w.led.open(v.holder.ID, false, stepMoved)
		if moved != nil && v.failedAt().After(moved.Failed) && v.failedAt().Sub(moved.At) <= tooOld && !w.paused() {
			moved.Step = stepClosed
			return w.tellOnce(v, "failed again soon after I moved it to "+moved.To+", this time not for quota or sign-in. It may need a hand.")
		}
		return "failed, but not for quota or sign-in"
	case old:
		return w.tellOnce(v, "failed more than two hours ago, so I leave it alone. It may need a hand.")
	case !known:
		return w.tellOnce(v, "failed with something like quota or sign-in that I do not know, so I do not move it. The reason is in runtime.failure.reason on its form.")
	}
	if w.opt.ask && (c.askFirst && (e == nil || e.Step != stepStranded) || w.worksAgain(ctx, v)) {
		_, quiet, unread := w.holdsQuietSeat(ctx, v.holder.ID, v.seat.Form)
		if unread != nil {
			w.fault("%s: %v", v.seat.Name, unread)
		}
		if !quiet {
			if verdict, wait := w.askFirst(v, c); wait {
				return verdict
			}
		}
	}
	return w.move(ctx, v, c)
}

func (w *watcher) entryFor(v view, s step) *entry {
	return &entry{Role: v.seat.Form, Aria: v.holder.ID, Failure: v.key(), Step: s, Failed: v.failedAt(), At: w.now(), From: v.board.route(), Shadow: !w.opt.act}
}

func (w *watcher) tellOnce(v view, note string) string {
	if w.opt.act && w.paused() {
		return "paused: would tell the King it " + note
	}
	w.led.Entries[v.key()] = w.entryFor(v, stepTold)
	w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Note: note})
	return "told the King: " + note
}

func (w *watcher) tellUnclearHolder(s seat, target string) string {
	w.tellSeatOnce(s, target, report{Seat: s.Name, Note: "names its holder by something that is not a full figaro id, so I cannot tell who sits there and do not watch it."})
	return "skipped: its target-aria is no full figaro id"
}

func (w *watcher) tellUnwatched(s seat, id string, why refusal) {
	w.tellSeatOnce(s, id+": "+string(why), report{Seat: s.Name, Aria: id, Note: "is not watched: " + string(why) + ". If it dies I do not move it."})
}

func (w *watcher) tellSeatOnce(s seat, what string, r report) {
	key := s.Form + "=" + what
	if e := w.led.Entries[key]; (e == nil || e.Shadow && w.opt.act) && !(w.opt.act && w.paused()) {
		w.led.Entries[key] = &entry{Role: s.Form, Step: stepTold, Failed: w.now(), At: w.now(), Shadow: !w.opt.act}
		w.tell(r)
	}
}

func (w *watcher) tell(r report) {
	r.Shadow = !w.opt.act
	w.led.Reports = append(w.led.Reports, r)
}

func (w *watcher) askFirst(v view, c cause) (string, bool) {
	now := w.now()
	first := w.led.open(v.holder.ID, !w.opt.act, stepSeen, stepAsked)
	if first != nil && v.failedAt().Sub(first.Failed) > secondWithin {
		first.Step, first.At = stepClosed, now
		first = nil
	}
	if first == nil {
		first = w.entryFor(v, stepSeen)
		first.Cause = c.name
		w.led.Entries[v.key()] = first
	}
	if v.failedAt().Sub(first.Failed) >= burst {
		return "", false
	}
	switch {
	case first.Step == stepSeen && now.Sub(v.failedAt()) < burst:
		return "failed: " + c.says + "; it gets a second try", true
	case first.Step == stepSeen:
		if w.opt.act && w.paused() {
			return "paused: would ask it to try again", true
		}
		first.Step, first.At = stepAsked, now
		w.log.Printf("%s: %s %s: %s", w.did("asked", "would ask"), v.seat.Name, short(v.holder.ID), c.says)
		if w.opt.act {
			w.sendLater(line{Aria: v.holder.ID, About: v.about(v.board.Provider), Text: "Seat failover (a program): your last turn FAILED midway: " + c.says + ". It may be over already, so please go on. " + halfDone + " If this turn fails too, I move you to another route."})
		}
		return "asked to try again", true
	case w.opt.act && first.AskedAt.IsZero():
		if now.Sub(first.At) > answerWithin && !first.Late && !w.paused() {
			first.Late = true
			w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Note: "failed (" + c.says + "), and for ten minutes I could not send it the line to try again. It stands still until that goes out; the log says what it waits for."})
		}
		return "its second try waits to be sent", true
	case now.Sub(first.At) > answerWithin && now.Sub(first.AskedAt) > answerWithin:
		first.Step = stepTold
		w.led.Entries[v.key()] = w.entryFor(v, stepTold)
		w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Note: "failed (" + c.says + "). I asked it to try again and no turn came of it in ten minutes, so I did not move it."})
		return "told the King: no turn came of the second try", true
	}
	return "asked to try again, waiting", true
}

const halfDone = "Work may be half done: check what was finished before you repeat anything. Never rerun an order, a push or a switch from memory."

func (w *watcher) did(act, shadow string) string {
	if w.opt.act {
		return act
	}
	return "SHADOW " + shadow
}

func (w *watcher) move(ctx context.Context, v view, c cause) string {
	now := w.now()
	key := v.key()
	e := w.led.Entries[key]
	again := e != nil && e.Step == stepMoving && !e.Shadow
	if !again {
		if now.Before(w.led.HoldUntil) {
			w.stranded = true
			return "dead: " + c.says + "; no moves before " + clockTime(w.led.HoldUntil)
		}
		used, told := w.led.movesWithin(now, capWindow), &w.led.CapTold
		if !w.opt.act {
			used, told = w.led.shadowMovesWithin(now, capWindow), &w.led.ShadowCapTold
		}
		if used >= capMoves {
			if since := now.Sub(*told); since >= capWindow || since < 0 {
				*told = now
				w.tell(report{Note: fmt.Sprintf("I moved %d seats in an hour and stop there. %s and any other dead seat wait until the oldest move is an hour old.", capMoves, v.seat.Name)})
			}
			w.stranded = true
			return "dead: " + c.says + "; the cap of moves is reached"
		}
	}
	if w.opt.act && w.paused() {
		return "paused: would move it: " + c.says
	}
	var to answer
	if w.opt.act {
		var none string
		if to, none = w.routeFor(ctx, v); none != "" {
			return w.strand(v, c, none)
		}
	}
	if why := w.changed(ctx, v); why != "" {
		return why
	}
	if w.opt.act && w.paused() {
		return "paused: would move it: " + c.says
	}
	if !again {
		e = w.entryFor(v, stepMoving)
		e.Cause = c.name
		w.led.Entries[key] = e
	}
	if !w.opt.act {
		e.Step = stepMoved
		w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Cause: c.says, To: "the first route that answers"})
		w.log.Printf("SHADOW would move: %s %s %s -> the first of %s that answers: %s", v.seat.Name, short(v.holder.ID), e.From, strings.Join(w.cfg.Routes, ", "), c.says)
		return "would move: " + c.says
	}
	e.Outfit, e.To = to.outfit, to.route
	if !again {
		w.led.Moves = append(w.led.Moves, now)
	}
	e.Tries++
	if w.save() != nil {
		return "dead: " + c.says + "; not moved, the ledger cannot be written"
	}
	rerouteErr := w.fig.Reroute(ctx, v.holder.ID, e.Outfit)
	done, err := w.finish(ctx, v, e)
	if done {
		return "moved: " + c.says
	}
	if rerouteErr == nil {
		rerouteErr = err
	}
	if rerouteErr == nil {
		rerouteErr = errors.New("figaro took the reroute, but the route did not change")
	}
	w.fault("%s %s: move %d of %d: %v", v.seat.Name, short(v.holder.ID), e.Tries, rerouteTries, rerouteErr)
	if e.Tries >= rerouteTries {
		e.Step, e.At = stepFailed, now
		w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Note: "is dead (" + c.says + ") and I could not move it in three tries. It needs a hand."})
	}
	return "dead: " + c.says + "; the move did not work"
}

func (w *watcher) askRoutes(ctx context.Context) []answer {
	now := w.now()
	if w.answers != nil || !w.opt.act || w.paused() || now.Sub(w.led.AskedRoutes) < askRoutesPast && !w.led.AskedRoutes.After(now) {
		return w.answers
	}
	w.answers = make([]answer, len(w.cfg.Routes))
	var asked sync.WaitGroup
	for i, outfit := range w.cfg.Routes {
		asked.Go(func() { w.answers[i] = w.fig.Ask(ctx, outfit) })
	}
	asked.Wait()
	for i := range w.answers {
		w.answers[i].outfit = w.cfg.Routes[i]
		w.log.Printf("asked %s", w.answers[i])
	}
	return w.answers
}

func (w *watcher) worksAgain(ctx context.Context, v view) bool {
	now := w.now()
	if !w.opt.act || now.Before(w.led.HoldUntil) || w.led.movesWithin(now, capWindow) >= capMoves {
		return false
	}
	return w.led.open(v.holder.ID, false, stepSeen, stepAsked) != nil ||
		slices.ContainsFunc(w.askRoutes(ctx), func(a answer) bool { return a.well && a.route == v.board.route() })
}

func (w *watcher) routeFor(ctx context.Context, v view) (answer, string) {
	answers := w.askRoutes(ctx)
	if answers == nil {
		return answer{}, "no route answered at " + clockTime(w.led.AskedRoutes)
	}
	var silent []string
	for _, a := range answers {
		switch {
		case !a.well:
			silent = append(silent, a.String())
		case a.route == v.board.route():
			silent = append(silent, a.outfit+" answers, but that is where it failed")
		case w.led.cameFrom(v.holder.ID, a.route):
			silent = append(silent, a.outfit+" answers, but I moved it away from there and never move a seat back")
		default:
			return a, ""
		}
	}
	return answer{}, strings.Join(silent, "; ")
}

func (w *watcher) strand(v view, c cause, none string) string {
	w.stranded = true
	if w.answers != nil {
		w.led.AskedRoutes = w.now()
	}
	if e := w.led.Entries[v.key()]; e == nil || e.Step != stepStranded {
		e = w.entryFor(v, stepStranded)
		e.Cause = c.name
		w.led.Entries[v.key()] = e
		w.tell(report{Seat: v.seat.Name, Aria: v.holder.ID, Note: "is dead (" + c.says + ") and I have no route to move it to: " + none + ". I ask again every ten minutes."})
	}
	return "stranded: " + c.says + "; " + none
}

func (w *watcher) changed(ctx context.Context, v view) string {
	id, err := w.fig.Holder(ctx, v.seat.Form)
	if err != nil {
		w.fault("%s: %v", v.seat.Name, err)
		return "unread: " + err.Error()
	}
	if id != v.holder.ID {
		return "the role has a new holder, judged by the next run"
	}
	b, err := w.fig.Board(ctx, id)
	if err != nil {
		w.fault("%s: %v", v.seat.Name, err)
		return "unread: " + err.Error()
	}
	if b.Provider != v.board.Provider || b.Model != v.board.Model || b.Failure == nil || *b.Failure != *v.board.Failure {
		return "changed since it was read, judged by the next run"
	}
	arias, err := w.fig.Arias(ctx)
	if err != nil {
		w.fault("%s: %v", v.seat.Name, err)
		return "unread: " + err.Error()
	}
	if s := arias[id].State; s != "idle" && s != "dormant" {
		return "in a turn, judged when it ends"
	}
	return ""
}

func (w *watcher) finish(ctx context.Context, v view, e *entry) (bool, error) {
	b, err := w.fig.Board(ctx, v.holder.ID)
	if err != nil {
		w.fault("%s %s: reading the route back: %v", v.seat.Name, short(v.holder.ID), err)
		return false, err
	}
	if b.route() != e.To {
		return false, nil
	}
	says, gaveUp := causeSays(e.Cause), e.Step == stepFailed
	e.Step, e.At = stepMoved, w.now()
	w.dead[v.seat.Form] = b.Failure != nil && failureKey(v.holder.ID, *b.Failure) != e.Failure && w.isDead(view{seat: v.seat, holder: v.holder, board: b})
	r := report{Seat: v.seat.Name, Aria: v.holder.ID, Cause: says, To: e.To + " with -O " + e.Outfit}
	if gaveUp {
		r.Cause, r.To, r.Note = "", "", "is on "+e.To+" now, after my three tries. It was dead: "+says+"."
	}
	if b.TTL != "0" {
		r.Note = strings.TrimSpace(r.Note + " Its system.ttl is " + orNone(b.TTL) + ", not 0.")
	}
	about := &subject{Role: v.seat.Form, Aria: v.holder.ID, Failure: e.Failure, Provider: b.Provider}
	holder, err := w.fig.Holder(ctx, v.seat.Form)
	still := err != nil || holder == v.holder.ID
	tell, quiet, unread := w.holdsQuietSeat(ctx, v.holder.ID, v.seat.Form)
	if unread != nil {
		w.fault("%s: %v", v.seat.Name, unread)
	}
	switch {
	case b.Failure == nil || failureKey(v.holder.ID, *b.Failure) != e.Failure:
		r.Note = strings.TrimSpace(r.Note + " It has had another turn since, so I sent it no line to go on.")
	case !still:
		r.Note = strings.TrimSpace(r.Note + " It no longer holds the role: " + orNobody(holder) + " does, and the next run judges that.")
	case quiet:
		r.Note = strings.TrimSpace(r.Note + " I sent it no line to go on, because a switch may be half done.")
		for _, role := range tell {
			w.sendLater(line{Role: role, About: about, Text: fmt.Sprintf("Seat failover (a program): %s (%s) FAILED midway (%s) and now runs on %s. I did not tell it to go on, because a switch may be half done. Please check that first, then wake it.", v.seat.Name, short(v.holder.ID), says, e.To)})
		}
	case w.now().Sub(e.Failed) > tooOld:
		r.Note = strings.TrimSpace(r.Note + " Its failure is over two hours old, so I sent it no line to go on. It may need a hand.")
	case unread != nil:
		r.Note = strings.TrimSpace(r.Note + " I sent it no line to go on, because I could not read whether it also holds a seat where a switch may be half done. Please check it, then wake it.")
	default:
		w.sendLater(line{Aria: v.holder.ID, About: about, Text: fmt.Sprintf("Seat failover (a program): your last turn FAILED midway: %s. Your route is now %s. Please go on with that turn. %s When you hand over, pass -O %s until the King says otherwise, because your role's own route may still be dead, and check that the successor's system.ttl is 0: an outfit may give a newborn a lifetime.", says, e.To, halfDone, e.Outfit)})
	}
	w.led.Reports = append(w.led.Reports, r)
	for _, o := range w.led.Entries {
		if !o.Shadow && o.Aria == e.Aria && (o.Step == stepSeen || o.Step == stepAsked) {
			o.Step, o.At = stepClosed, w.now()
		}
	}
	w.log.Printf("moved: %s %s %s -> %s: %s", v.seat.Name, short(v.holder.ID), e.From, e.To, says)
	_ = w.save()
	return true, nil
}

func causeSays(name string) string {
	for _, c := range append([]cause{signedOut, windowUsedUp, quotaSpent}, causes()...) {
		if c.name == name {
			return c.says
		}
	}
	return name
}

func causes() []cause {
	out := make([]cause, len(textCauses))
	for i, t := range textCauses {
		out[i] = t.cause
	}
	return out
}

func (w *watcher) writeReport(now time.Time) {
	var real, shadow []report
	for _, r := range w.led.Reports {
		if r.Shadow {
			shadow = append(shadow, r)
		} else {
			real = append(real, r)
		}
	}
	w.led.Reports = nil
	if len(shadow) > 0 {
		w.log.Printf("SHADOW would tell the King: %s", strings.ReplaceAll(w.reportText(shadow), "\n", " "))
	}
	if len(real) > 0 {
		w.sendLater(line{Role: w.cfg.King, Text: w.reportText(real)})
	}
}

func (w *watcher) reportText(reports []report) string {
	var order []string
	moved := map[string][]string{}
	var notes []string
	for _, r := range reports {
		who := r.Seat
		if r.Aria != "" {
			who += " (" + short(r.Aria) + ")"
		}
		if r.To == "" {
			notes = append(notes, "- "+strings.TrimSpace(who+" "+r.Note))
			continue
		}
		head := r.Cause + ". Moved to " + r.To
		if _, seen := moved[head]; !seen {
			order = append(order, head)
		}
		moved[head] = append(moved[head], strings.TrimSpace("- "+who+". "+r.Note))
	}
	var parts []string
	for _, head := range order {
		parts = append(parts, fmt.Sprintf("%d with one cause: %s:\n%s", len(moved[head]), head, strings.Join(moved[head], "\n")))
	}
	if len(order) > 0 {
		parts = append(parts, "I never move a seat back. A successor is born on its role's own route, so hand over with the same -O until that route works.")
	}
	if len(notes) > 0 {
		parts = append(parts, strings.Join(notes, "\n"))
	}
	return "Seat failover (a program), dead seats: " + strings.Join(parts, "\n")
}

func (w *watcher) sendLater(l line) {
	l.At = w.now()
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%d|%d", l.Role, l.Aria, l.Text, l.At.UnixNano(), len(w.led.Lines)))
	l.Key = "sf-" + hex.EncodeToString(sum[:8])
	l.Text += " [" + l.Key + "]"
	w.led.Lines = append(w.led.Lines, &l)
}

func (w *watcher) copyLateLines(now time.Time) (copied bool) {
	for _, l := range slices.Clone(w.led.Lines) {
		if l.Role != w.cfg.King || l.Copied || now.Sub(l.At) < copyAfter {
			continue
		}
		l.Copied, copied = true, true
		for _, role := range w.cfg.Second {
			w.sendLater(line{Role: role, CopyOf: l.Key, Text: "The King has not got this message since " + clockTime(l.At) + ". Please see to it that he does, or act for him.\n" + l.Text})
		}
	}
	return copied
}

func (w *watcher) deliver(ctx context.Context) {
	if len(w.led.Lines) == 0 || w.paused() {
		return
	}
	arias, err := w.fig.Arias(ctx)
	if err != nil {
		w.log.Printf("%d lines wait: %v", len(w.led.Lines), err)
		return
	}
	for _, l := range slices.Clone(w.led.Lines) {
		if w.paused() {
			return
		}
		if l.CopyOf != "" && !w.led.waits(l.CopyOf) {
			w.log.Printf("%s to %s is not needed: the King has his message", l.Key, l.reader())
			w.finished(l)
			continue
		}
		over, err := w.send(ctx, l, arias)
		if err != nil {
			w.log.Printf("%s to %s waits: %v", l.Key, l.reader(), err)
			continue
		}
		if over != nil {
			w.log.Printf("%s to %s dropped: %s", l.Key, l.reader(), over.Why)
			over.To, over.At = l.reader(), w.now()
			w.led.Dropped = append(w.led.Dropped, *over)
			note := "got no line from me after all: " + over.Why + "."
			if over.Unsure {
				note = "was sent a line and I cannot tell whether it arrived. I do not send it again: " + over.Why + "."
			}
			w.led.Reports = append(w.led.Reports, report{Seat: w.seatName(l), Note: note})
		} else if l.Aria != "" {
			if e := w.led.open(l.Aria, false, stepAsked); e != nil {
				e.AskedAt = w.now()
			}
		}
		w.finished(l)
	}
}

func (w *watcher) finished(l *line) {
	w.led.Lines = slices.DeleteFunc(w.led.Lines, func(o *line) bool { return o == l })
	_ = w.save()
}

func (w *watcher) seatName(l *line) string {
	role := l.Role
	if l.About != nil && role == "" {
		role = l.About.Role
	}
	for _, s := range w.cfg.Seats {
		if s.Form == role {
			return s.Name
		}
	}
	return l.reader()
}

func (l *line) reader() string {
	if l.Role != "" {
		return l.Role
	}
	return short(l.Aria)
}

func living(a aria) bool { return a.ID != "" && a.RetiredAt == nil && a.ReapedAt == nil }

func (w *watcher) send(ctx context.Context, l *line, arias map[string]aria) (*dropped, error) {
	to, wait := l.Aria, error(nil)
	if to == "" {
		to, wait = w.fig.Holder(ctx, l.Role)
	}
	unsure := false
	if l.Sent > 0 {
		landed, err := false, wait
		if err == nil && to != "" {
			landed, err = w.fig.Landed(ctx, to, l.Key)
		}
		if landed {
			return nil, nil
		}
		unsure = err != nil || to == ""
		wait = err
	}
	switch {
	case l.Aria != "" && !living(arias[to]):
		return &dropped{Why: "it is gone", Unsure: unsure}, nil
	case l.About != nil && w.now().Sub(l.At) > tooOld:
		return &dropped{Why: "the line is two hours old", Unsure: unsure}, nil
	case wait != nil:
		return nil, wait
	case !living(arias[to]):
		return nil, errors.New("the role has no living holder")
	case l.Role != "" && w.dead[l.Role]:
		return nil, errors.New("its reader is dead")
	}
	if l.About != nil {
		if why, err := w.outdated(ctx, l, arias); why != "" || err != nil {
			return &dropped{Why: why}, err
		}
	}
	l.Sent++
	if err := w.save(); err != nil {
		return nil, err
	}
	return nil, w.fig.Send(ctx, to, l.Text)
}

func (w *watcher) outdated(ctx context.Context, l *line, arias map[string]aria) (string, error) {
	a := l.About
	holder, err := w.fig.Holder(ctx, a.Role)
	if err != nil {
		return "", err
	}
	if holder != a.Aria {
		return "the role has another holder", nil
	}
	if l.Aria != "" {
		_, quiet, unread := w.holdsQuietSeat(ctx, l.Aria, "")
		if quiet {
			return "it holds a seat that gets no line to go on", nil
		}
		if unread != nil {
			return "", unread
		}
	}
	b, err := w.fig.Board(ctx, a.Aria)
	if err != nil {
		return "", err
	}
	if b.Failure == nil || failureKey(a.Aria, *b.Failure) != a.Failure {
		return "that failure is over", nil
	}
	if b.Provider != a.Provider {
		return "its route has changed", nil
	}
	if s := arias[a.Aria].State; s != "idle" && s != "dormant" {
		return "", errors.New("the seat is in a turn")
	}
	return "", nil
}

func clockTime(t time.Time) string { return t.Local().Format("15:04") }

func short(id string) string { return id[:min(8, len(id))] }

func orNobody(id string) string {
	if id == "" {
		return "nobody"
	}
	return short(id)
}

func orNone(s string) string {
	if s == "" {
		return "not set"
	}
	return s
}
