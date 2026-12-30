package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	callerLabel = "figaro-seat-failover"
	noSelfSpawn = "FIGARO_NO_SELF_SPAWN"
	callTimeout = 20 * time.Second
	landedTurns = "20"
	answerLimit = 75 * time.Second
	answerPause = 2 * time.Second
)

var callerEnv = []string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER", noSelfSpawn}

type aria struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	CreatedAt int64  `json:"created_at"`
	RetiredAt *int64 `json:"retired_at"`
	ReapedAt  *int64 `json:"reaped_at"`
}

type board struct {
	Provider string
	Model    string
	TTL      string
	Failure  *failure
}

func (b board) route() string { return b.Provider + "/" + b.Model }

type answer struct {
	outfit string
	route  string
	well   bool
	says   string
}

func (a answer) String() string {
	if a.well {
		return a.outfit + ": " + a.route + " answers"
	}
	return a.outfit + ": " + a.says
}

type figaro interface {
	Arias(ctx context.Context) (map[string]aria, error)
	Holder(ctx context.Context, role string) (string, error)
	Board(ctx context.Context, id string) (board, error)
	Ask(ctx context.Context, outfit string) answer
	Reroute(ctx context.Context, id, outfit string) error
	Send(ctx context.Context, id, text string) error
	Landed(ctx context.Context, id, key string) (bool, error)
}

type cli struct{ bin string }

func (c cli) Arias(ctx context.Context) (map[string]aria, error) {
	raw, err := c.call(ctx, "list", "list", "-j")
	if err != nil {
		return nil, err
	}
	var rows []aria
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("figaro list: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("figaro list: it names nobody")
	}
	out := make(map[string]aria, len(rows))
	for _, a := range rows {
		out[a.ID] = a
	}
	return out, nil
}

func (c cli) Holder(ctx context.Context, role string) (string, error) {
	raw, err := c.call(ctx, "form show", "form", "show", "--id", role, "-j")
	if err != nil {
		return "", err
	}
	top := object(raw)
	if top == nil {
		return "", fmt.Errorf("role %s: its form is no object", role)
	}
	var id string
	if held := top["target-aria"]; isSet(held) && json.Unmarshal(held, &id) != nil {
		return "", fmt.Errorf("role %s: its target-aria is no text", role)
	}
	return id, nil
}

func (c cli) Board(ctx context.Context, id string) (board, error) {
	raw, err := c.call(ctx, "form show", "form", "show", "--id", id, "-j")
	if err != nil {
		return board{}, err
	}
	return parseBoard(raw)
}

func object(raw json.RawMessage) map[string]json.RawMessage {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil {
		return nil
	}
	return o
}

func isSet(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

var (
	routeWord = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9@._:/+-]{0,99}\z`)
	ttlWord   = regexp.MustCompile(`\A[0-9a-z.]{1,20}\z`)
)

type refusal string

func (r refusal) Error() string { return string(r) }

func parseBoard(raw []byte) (board, error) {
	var b board
	top := object(raw)
	if top == nil {
		return b, fmt.Errorf("its board is no object")
	}
	if isSet(top["target-aria"]) {
		return b, refusal("its board carries target-aria, so a reroute would follow that to another figaro")
	}
	system := object(top["system"])
	if json.Unmarshal(system["provider"], &b.Provider) != nil || json.Unmarshal(system["model"], &b.Model) != nil ||
		!routeWord.MatchString(b.Provider) || !routeWord.MatchString(b.Model) {
		return board{}, refusal("its board names no readable provider and model")
	}
	if ttl := system["ttl"]; isSet(ttl) {
		if b.TTL = strings.Trim(string(ttl), `"`); !ttlWord.MatchString(b.TTL) {
			b.TTL = "unreadable"
		}
	}
	record := object(top["runtime"])["failure"]
	if !isSet(record) || string(record) == "{}" {
		return b, nil
	}
	var f failure
	parts := object(record)
	for _, m := range []struct {
		key  string
		into any
	}{{"reason", &f.Reason}, {"category", &f.Category}, {"turn", &f.Turn}, {"at", &f.At}} {
		if json.Unmarshal(parts[m.key], m.into) != nil {
			return board{}, refusal("its failure record has no readable " + m.key)
		}
	}
	b.Failure = &f
	return b, nil
}

func (c cli) Reroute(ctx context.Context, id, outfit string) error {
	_, err := c.call(ctx, "reroute", "reroute", "--id", id, "-O", outfit)
	return err
}

func (c cli) Ask(ctx context.Context, outfit string) answer {
	raw, err := c.call(ctx, "new", "new", "-f", "-j", "-O", outfit, "-S", "system.ttl=15m", "--", "Reply with the one word: ready")
	var born struct {
		ID string `json:"aria_id"`
	}
	if err == nil && (json.Unmarshal(raw, &born) != nil || !fullID.MatchString(born.ID)) {
		err = errors.New("figaro new: it names no figaro")
	}
	if err != nil {
		return answer{says: "it could not be asked: " + err.Error()}
	}
	defer c.call(context.WithoutCancel(ctx), "kill", "kill", born.ID)
	a := answer{says: "it gave no answer in time"}
	for until := time.Now().Add(answerLimit); ctx.Err() == nil && time.Now().Before(until); time.Sleep(answerPause) {
		b, err := c.Board(ctx, born.ID)
		if err != nil {
			continue
		}
		a.route = b.route()
		if b.Failure != nil {
			a.says = "it refused (" + cmp.Or(b.Failure.Category, "no category") + ")"
			return a
		}
		if shown, err := c.call(ctx, "show", "show", born.ID, "-n", "1", "-j"); err == nil && endedOnAWord(shown) {
			rounds, err := c.call(ctx, "doctor provider", "doctor", "provider", "--id", born.ID, "-j", "-c", "20")
			if err != nil {
				a.says = "it answers, but whether that is paid by use cannot be read: " + err.Error()
			} else if a.says = paidByUse(rounds); a.says == "" {
				a.well = true
			}
			return a
		}
	}
	return a
}

func paidByUse(rounds []byte) string {
	var seen struct {
		Rounds []struct {
			Status int               `json:"status"`
			Limits map[string]string `json:"rate_limit"`
		} `json:"rounds"`
	}
	if err := json.Unmarshal(rounds, &seen); err != nil {
		return "it answers, but whether that is paid by use cannot be read"
	}
	answered := false
	for _, r := range seen.Rounds {
		if r.Status != 200 {
			continue
		}
		answered = true
		claim, extra := r.Limits["unified-representative-claim"], r.Limits["unified-overage-status"]
		switch {
		case r.Limits["unified-status"] == "" || claim == "":
			return "it answers, but names no subscription, so it may be paid by use"
		case claim == "overage" || extra != "rejected":
			return "it answers from a subscription that may go on into paid extra use (" + cmp.Or(extra, "not said") + ")"
		}
	}
	if !answered {
		return "it answers, but shows no request, so it may be paid by use"
	}
	return ""
}

func endedOnAWord(shown []byte) bool {
	var turns struct {
		Parts []struct {
			Sealed bool `json:"sealed"`
			Nodes  []struct {
				Type string `json:"type"`
			} `json:"nodes"`
		} `json:"parts"`
	}
	if json.Unmarshal(shown, &turns) != nil || len(turns.Parts) == 0 {
		return false
	}
	last := turns.Parts[len(turns.Parts)-1]
	return last.Sealed && len(last.Nodes) > 0 && last.Nodes[len(last.Nodes)-1].Type == "prose"
}

func (c cli) Send(ctx context.Context, id, text string) error {
	_, err := c.call(ctx, "send", "send", "-f", "--id", id, "--", text)
	return err
}

func (c cli) Landed(ctx context.Context, id, key string) (bool, error) {
	queued, err := c.call(ctx, "queue ls", "queue", "ls", "--id", id, "-j")
	if err != nil {
		return false, err
	}
	if bytes.Contains(queued, []byte(key)) {
		return true, nil
	}
	shown, err := c.call(ctx, "show", "show", id, "-n", landedTurns, "-j")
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
		return nil, fmt.Errorf("figaro %s: %s", verb, faultLine(stderr.String(), err.Error()))
	}
	return out, nil
}

func withoutCallerEnv(env []string) []string {
	kept := make([]string, 0, len(env)+2)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(callerEnv, key) {
			kept = append(kept, kv)
		}
	}
	return kept
}

func faultLine(stderr, fallback string) string {
	for l := range strings.Lines(stderr) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "warning:") {
			return l
		}
	}
	return fallback
}
