package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"figaro-failover-alarm/king"
)

const (
	callTimeout = 20 * time.Second
	hushTimeout = 100 * time.Second
	silentPast  = 10 * time.Minute
	signature   = "Merlin alarm"
	nobody      = "no-such-recipient"
)

type programs struct {
	king.Figaro
	failover string
	dir      string
	acts     bool
	hush     string
	route    string
	now      func() time.Time
}

type failoverStatus struct {
	Schema   int       `json:"schema"`
	Mode     string    `json:"mode"`
	CleanAt  time.Time `json:"clean_at"`
	Paused   bool      `json:"paused"`
	Oldest   time.Time `json:"oldest_line_at"`
	Stranded time.Time `json:"stranded_since"`
}

func (p programs) Failover(ctx context.Context) trouble {
	raw, _ := king.Run(ctx, callTimeout, programName, "", p.failover, "status", "-j", "--state", p.dir)
	var st failoverStatus
	if json.Unmarshal(raw, &st) != nil || st.Schema != 1 {
		return trouble{says: "leaves no status that can be read"}
	}
	return st.trouble(p.now(), p.acts)
}

func (st failoverStatus) trouble(now time.Time, acts bool) trouble {
	switch {
	case st.Paused:
		return trouble{says: "is paused"}
	case st.CleanAt.IsZero():
		return trouble{says: "has never had a clean run"}
	case now.Sub(st.CleanAt) > silentPast || st.CleanAt.Sub(now) > clockSlack:
		return trouble{says: "has been silent since " + clockTime(st.CleanAt, now)}
	case acts && st.Mode != "act":
		return trouble{says: "only looks and moves nobody, though it is set to act"}
	case !st.Stranded.IsZero() && now.Sub(st.Stranded) > silentPast:
		return trouble{says: "has had a dead seat it cannot move since " + clockTime(st.Stranded, now)}
	case !st.Oldest.IsZero() && now.Sub(st.Oldest) > silentPast:
		return trouble{says: "has held a message back since " + clockTime(st.Oldest, now), stuck: true}
	}
	return trouble{}
}

var (
	httpCode     = regexp.MustCompile(`\bHTTP ([0-9]{3})\b`)
	heraldAccept = regexp.MustCompile(`(?m)^sent to `)
	neverLeft    = regexp.MustCompile(`mint token|dial tcp|no such host|connection refused|network is unreachable`)
)

func judgeHerald(out string, err error) (outcome, error) {
	if err == nil || heraldAccept.MatchString(out) {
		return went, nil
	}
	var gone *king.Gone
	if !errors.As(err, &gone) {
		return notReached, errors.New("hush could not be run")
	}
	if gone.TimedOut {
		return unknown, errors.New("herald gave no answer in time")
	}
	if !strings.Contains(gone.Output, "herald:") {
		return notReached, errors.New("hush did not get as far as herald")
	}
	code := ""
	if codes := httpCode.FindAllStringSubmatch(gone.Output, -1); len(codes) > 0 {
		code = codes[len(codes)-1][1]
	}
	switch {
	case neverLeft.MatchString(gone.Output):
		return notReached, errors.New("herald or the sign-in to it cannot be reached")
	case strings.HasPrefix(code, "4"):
		return refused, errors.New("herald refused with HTTP " + code)
	case code == "503", code == "530", code == "502" && !strings.Contains(gone.Output, "telegram:"):
		return notReached, errors.New("herald is down: HTTP " + code)
	case code != "":
		return unknown, errors.New("herald failed with HTTP " + code)
	}
	return unknown, errors.New("the connection to herald broke")
}

func (p programs) say(ctx context.Context, to, text string) (string, error) {
	out, err := king.Run(ctx, hushTimeout, programName, text, p.hush, "herald", "say", "--to", to, "--from", signature, "--no-button")
	return string(out), err
}

func (p programs) Call(ctx context.Context, text string) (outcome, error) {
	return judgeHerald(p.say(ctx, p.route, text))
}

func (p programs) Reaches(ctx context.Context) (outcome, error) { return p.Probe(ctx) }

func (p programs) Probe(ctx context.Context) (outcome, error) {
	out, err := p.say(ctx, nobody, "a test that must reach nobody")
	result, fault := judgeHerald(out, err)
	if result == went {
		return went, errors.New("herald took a message for " + nobody + ", who must not exist")
	}
	if says := err.Error(); strings.Contains(says, fmt.Sprintf("unknown recipient %q", nobody)) && strings.Contains(says, "HTTP 400") {
		return refused, nil
	}
	return result, fault
}
