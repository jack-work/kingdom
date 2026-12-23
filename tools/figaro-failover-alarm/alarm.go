package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"figaro-failover-alarm/king"
)

const (
	twoChecks    = 4 * time.Minute
	missedRuns   = 15 * time.Minute
	forgetPast   = 24 * time.Hour
	kingAnswers  = 30 * time.Minute
	kingIsBusy   = 60 * time.Minute
	goodChecks   = 3
	askAnswered  = 2 * time.Hour
	askCalled    = 24 * time.Hour
	callApart    = 12 * time.Hour
	probeEvery   = 24 * time.Hour
	heraldRest   = time.Hour
	noteLasts    = 24 * time.Hour
	holdAtMost   = 2 * time.Hour
	clockSlack   = time.Minute
	stateVersion = 1
)

type trouble struct {
	says  string
	stuck bool
}

type outcome int

const (
	went outcome = iota
	refused
	notReached
	unknown
)

type outside interface {
	Failover(ctx context.Context) trouble
	Holder(ctx context.Context, role string) (string, error)
	Listen(ctx context.Context, id, key string) (king.Reading, error)
	Landed(ctx context.Context, id, key string) (bool, error)
	Send(ctx context.Context, id, text string) error
	Call(ctx context.Context, text string) (outcome, error)
	Reaches(ctx context.Context) (outcome, error)
	Probe(ctx context.Context) (outcome, error)
}

type episode struct {
	Since    time.Time     `json:"since"`
	Trouble  string        `json:"trouble"`
	Stuck    bool          `json:"stuck,omitempty"`
	Good     int           `json:"good_checks,omitempty"`
	Key      string        `json:"key,omitempty"`
	Tried    string        `json:"tried,omitempty"`
	To       string        `json:"to,omitempty"`
	Asked    time.Time     `json:"asked,omitzero"`
	Told     time.Time     `json:"told,omitzero"`
	Waited   time.Duration `json:"waited,omitempty"`
	Answered time.Time     `json:"answered,omitzero"`
	Called   time.Time     `json:"called,omitzero"`
	Reopened bool          `json:"reopened,omitempty"`
	Unsure   bool          `json:"unsure,omitempty"`
}

type call struct {
	Begun   time.Time `json:"begun,omitzero"`
	Tries   int       `json:"tries,omitempty"`
	Settled bool      `json:"settled,omitempty"`
}

type note struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

type probe struct {
	Next  time.Time `json:"next,omitzero"`
	Good  time.Time `json:"good,omitzero"`
	Fault string    `json:"fault,omitempty"`
}

type state struct {
	Schema   int       `json:"schema"`
	LastRun  time.Time `json:"last_run,omitzero"`
	BadSince time.Time `json:"bad_since,omitzero"`
	LastLine time.Time `json:"last_line,omitzero"`
	Episode  *episode  `json:"episode,omitempty"`
	Hold     *hold     `json:"hold,omitempty"`
	Notes    []note    `json:"notes,omitempty"`
	Probe    probe     `json:"probe"`
	Rest     time.Time `json:"herald_rest_until,omitzero"`
	Call     call      `json:"call,omitzero"`
}

type alarm struct {
	out  outside
	king string
	now  time.Time
	log  *log.Logger
	st   *state
	save func() error
}

func (a *alarm) run(ctx context.Context, held *hold) error {
	gap := a.now.Sub(a.st.LastRun)
	watched := gap >= 0 && gap <= missedRuns
	if !watched {
		a.st.BadSince = time.Time{}
	}
	if gap > forgetPast && a.st.Episode != nil {
		a.log.Print("the last check is over a day old; its episode is closed")
		a.st.Episode, a.st.Call.Settled = nil, true
	}
	a.st.bringBack(a.now)
	t := a.out.Failover(ctx)
	if t.says == "" {
		a.recover(watched)
	} else {
		a.bad()
	}
	switch held := a.judgeHold(held, t); {
	case held:
		a.listenOn(ctx)
	case t.says != "":
		a.pursue(ctx, t, watched, gap)
	}
	a.probe(ctx)
	a.st.LastRun = a.now
	if err := a.save(); err != nil {
		return err
	}
	a.sendNotes(ctx)
	return a.save()
}

func (st *state) bringBack(now time.Time) {
	stored := []*time.Time{&st.BadSince, &st.LastLine, &st.Call.Begun}
	if e := st.Episode; e != nil {
		stored = append(stored, &e.Since, &e.Asked, &e.Told, &e.Answered, &e.Called)
	}
	for _, t := range stored {
		if t.After(now) {
			*t = now
		}
	}
}

func (a *alarm) bad() {
	if a.st.BadSince.IsZero() {
		a.st.BadSince = a.now
	}
	if a.st.Episode != nil {
		a.st.Episode.Good = 0
	}
}

func (a *alarm) recover(watched bool) {
	a.st.BadSince = time.Time{}
	e := a.st.Episode
	if e == nil {
		return
	}
	if !watched {
		e.Good = 0
	}
	if e.Good++; e.Good < goodChecks {
		a.log.Printf("the seat failover works; the episode ends if it is so at %d more checks", goodChecks-e.Good)
		return
	}
	a.log.Print("the seat failover works again")
	if !e.Told.IsZero() {
		a.tell("the seat failover works again. Before: it " + e.Trouble + ".")
	}
	a.st.Call.Settled = true
	a.st.Episode = nil
}

func (a *alarm) judgeHold(held *hold, t trouble) bool {
	active := held != nil && a.now.Before(held.Until)
	if a.st.Hold != nil && (!active || !a.st.Hold.From.Equal(held.From)) {
		a.log.Printf("the hold by %s has ended", a.st.Hold.By)
		if t.says != "" {
			a.tell(fmt.Sprintf("the hold by %s (%s) has ended, and the seat failover %s.", a.st.Hold.By, a.st.Hold.Why, t.says))
		}
		a.st.Hold = nil
	}
	if active && a.st.Hold == nil {
		a.log.Printf("hold by %s until %s: %s", held.By, a.clock(held.Until), held.Why)
		a.st.Hold = held
	}
	return active
}

func (a *alarm) listenOn(ctx context.Context) {
	e := a.st.Episode
	if e == nil || e.To == "" || !e.Answered.IsZero() {
		return
	}
	if said, err := a.out.Listen(ctx, e.To, e.Key); err == nil && said.State == king.Answered {
		a.answered(e)
	}
}

func (a *alarm) answered(e *episode) {
	a.log.Print("the King has answered")
	e.Answered = a.now
	e.Reopened, e.Unsure = !e.Called.IsZero(), false
	a.st.Call.Settled = true
}

func (a *alarm) pursue(ctx context.Context, t trouble, watched bool, gap time.Duration) {
	e := a.st.Episode
	if e == nil {
		if a.now.Sub(a.st.BadSince) < twoChecks {
			a.log.Printf("the seat failover %s; told if it is so at the next check too", t.says)
			return
		}
		e = &episode{Since: a.st.BadSince}
		a.st.Episode = e
	}
	e.Trouble, e.Stuck = t.says, t.stuck
	if a.askAgain(e) {
		*e = episode{Since: e.Since, Trouble: e.Trouble, Stuck: e.Stuck, Told: e.Told, Called: e.Called, Reopened: e.Reopened, Unsure: e.Unsure}
	}
	if e.Key == "" {
		if next := a.st.LastLine.Add(askAnswered); a.now.Before(next) {
			a.log.Printf("the seat failover %s; the King had a line about it at %s, so I ask him at %s", t.says, a.clock(a.st.LastLine), a.clock(next))
			return
		}
		e.Key, e.Asked = keyFor("fa", e.Since, a.now), a.now
	} else if watched {
		e.Waited += gap
	}
	if e.Answered.IsZero() && !a.tellKing(ctx, e) && watched {
		a.callGluck(ctx, e)
	}
}

func (a *alarm) askAgain(e *episode) bool {
	if !e.Called.IsZero() && !e.Reopened {
		return !e.Asked.IsZero() && a.now.Sub(e.Asked) >= askCalled
	}
	return !e.Answered.IsZero() && a.now.Sub(e.Answered) >= askAnswered
}

func (a *alarm) tellKing(ctx context.Context, e *episode) (leaveItThere bool) {
	id, err := a.out.Holder(ctx, a.king)
	if err == nil && id == "" {
		err = errors.New("nobody holds his role")
	}
	if err != nil {
		a.log.Printf("the King cannot be reached: %v", err)
		return e.Waited < kingAnswers
	}
	if e.To != id && e.Tried == id {
		if landed, err := a.out.Landed(ctx, id, e.Key); err == nil && landed {
			a.reached(e, id)
		}
	}
	if e.To != id {
		e.Tried = id
		if err := a.save(); err != nil {
			a.log.Printf("the line to the King waits: %v", err)
		} else if err := a.out.Send(ctx, id, a.lineToKing(e)); err != nil {
			a.log.Printf("the line to the King: %v", err)
		} else {
			a.log.Printf("told the King (%s): the seat failover %s", short(id), e.Trouble)
			a.reached(e, id)
		}
		return e.Waited < kingAnswers
	}
	said, err := a.out.Listen(ctx, id, e.Key)
	if err != nil {
		a.log.Printf("whether the King answered: %v", err)
	}
	switch {
	case said.State == king.Answered:
		a.answered(e)
		return true
	case said.State == king.Busy:
		return e.Waited < kingIsBusy
	}
	return e.Waited < kingAnswers
}

func (a *alarm) reached(e *episode, id string) {
	e.To, a.st.LastLine = id, a.now
	if e.Told.IsZero() {
		e.Told = a.now
	}
}

func (a *alarm) lineToKing(e *episode) string {
	text := "Failover alarm (a program): the seat failover " + e.Trouble + "."
	if !e.Stuck {
		text += " While that lasts no dead seat is moved."
	}
	text += " `figaro-seat-failover status` says more. "
	next := a.st.Call.Begun.Add(callApart)
	switch {
	case e.Unsure:
		text += "Nobody knows whether my Telegram to Gluck went out at " + a.clock(e.Called) + ". If you do not finish a turn after this line, I send another, but not before " + a.clock(next) + "."
	case !e.Called.IsZero() && !e.Reopened:
		text += "Gluck has had my one Telegram about it, at " + a.clock(e.Called) + "."
	case !a.st.Call.Begun.IsZero() && a.now.Add(kingAnswers).Before(next):
		text += "If you do not finish a turn after this line, I send Gluck a Telegram, but not before " + a.clock(next) + ": one in twelve hours is the most."
	default:
		text += "If you do not finish a turn after this line within 30 minutes, I send Gluck one Telegram."
	}
	return text + " [" + e.Key + "]"
}

func (a *alarm) callGluck(ctx context.Context, e *episode) {
	c := &a.st.Call
	again := !c.Settled && c.Tries == 1
	if a.heraldRests() || !again && (!e.Called.IsZero() && !e.Reopened && !e.Unsure || !c.Begun.IsZero() && a.now.Before(c.Begun.Add(callApart))) {
		return
	}
	if result, err := a.out.Reaches(ctx); err != nil {
		a.log.Printf("no Telegram yet, herald is not there: %v", err)
		a.restIfRefused(result)
		return
	}
	if end, ok := ctx.Deadline(); ok && time.Until(end) < hushTimeout {
		a.log.Print("no Telegram in this run, too little of it is left")
		return
	}
	before, was := *c, *e
	if again {
		*c = call{Begun: a.now, Tries: 2, Settled: true}
	} else {
		*c = call{Begun: a.now, Tries: 1}
	}
	e.Called, e.Reopened, e.Unsure = a.now, false, again
	if err := a.save(); err != nil {
		a.log.Printf("no Telegram, because I could not remember it: %v", err)
		*c, *e = before, was
		return
	}
	result, err := a.out.Call(ctx, a.telegram(e))
	switch {
	case result == went:
		a.log.Print("sent Gluck the one Telegram of this episode")
		c.Settled, e.Unsure = true, false
	case result == unknown && again:
		a.log.Printf("the second try of the Telegram has no answer either, so it counts as sent for twelve hours: %v", err)
	case result == unknown:
		a.log.Printf("nobody knows whether the Telegram went out; I send it once more at the next check: %v", err)
	default:
		a.log.Printf("the Telegram did not go: %v", err)
		a.restIfRefused(result)
		*c, *e = before, was
	}
	_ = a.save()
}

func (a *alarm) heraldRests() bool {
	return a.now.Before(a.st.Rest) && a.st.Rest.Sub(a.now) <= heraldRest
}

func (a *alarm) restIfRefused(result outcome) {
	if result == refused || result == went {
		a.st.Rest = a.now.Add(heraldRest)
	}
}

func (a *alarm) telegram(e *episode) string {
	return fmt.Sprintf("The figaros on Merlin have probably stopped working: the King of Spain has not answered since %s.\n\nTo start them again, run this on Merlin (ssh is fine):\n\n`wake-king`\n\nIf you do nothing, their work stands still; nothing written is lost.\n\nCause as far as I can tell: the program that switches them to another model when theirs fails %s.", a.clock(e.Asked), e.Trouble)
}

func (a *alarm) probe(ctx context.Context) {
	p := &a.st.Probe
	if a.heraldRests() || a.now.Before(p.Next) && p.Next.Sub(a.now) <= probeEvery {
		return
	}
	p.Next = a.now.Add(probeEvery)
	if a.save() != nil {
		return
	}
	result, err := a.out.Probe(ctx)
	if err == nil {
		if p.Fault != "" {
			a.tell("the way to Gluck's Telegram works again.")
		}
		p.Good, p.Fault = a.now, ""
		a.log.Print("the way to Gluck works; nothing was sent")
		return
	}
	p.Next = a.now.Add(2 * heraldRest)
	a.restIfRefused(result)
	a.log.Printf("the way to Gluck: %v", err)
	if p.Fault == "" {
		a.tell("if you died now, I could not reach Gluck: " + err.Error() + ". hush signs in both rou2 and herald, so the seats may lose their sign-in too. I try again every two hours and tell you when it works.")
	}
	p.Fault = err.Error()
}

func (a *alarm) tell(text string) {
	a.st.Notes = append(a.st.Notes, note{Text: "Failover alarm (a program): " + text, At: a.now})
}

func (a *alarm) sendNotes(ctx context.Context) {
	for len(a.st.Notes) > 0 {
		n := a.st.Notes[0]
		if a.now.Sub(n.At) > noteLasts {
			a.log.Printf("dropped after a day: %s", n.Text)
			a.st.Notes = slices.Delete(a.st.Notes, 0, 1)
			continue
		}
		id, err := a.out.Holder(ctx, a.king)
		if err == nil && id == "" {
			err = errors.New("nobody holds his role")
		}
		if err == nil {
			err = a.out.Send(ctx, id, n.Text)
		}
		if err != nil {
			a.log.Printf("%d notes to the King wait: %v", len(a.st.Notes), err)
			return
		}
		a.st.Notes = slices.Delete(a.st.Notes, 0, 1)
		_ = a.save()
	}
}

func keyFor(prefix string, times ...time.Time) string {
	sum := sha256.Sum256(fmt.Append(nil, times))
	return prefix + "-" + hex.EncodeToString(sum[:6])
}

func (a *alarm) clock(t time.Time) string { return clockTime(t, a.now) }

func clockTime(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.YearDay() == now.YearDay() && t.Year() == now.Year() {
		return t.Format("15:04")
	}
	return t.Format("15:04 on Mon Jan 2")
}

func short(id string) string { return id[:min(8, len(id))] }
