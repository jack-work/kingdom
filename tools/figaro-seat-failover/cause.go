package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	rou2Provider = "rou2"
	categoryAuth = "auth"
	categoryRate = "rate_limited"
	categoryText = "provider_error"
)

type failure struct {
	Reason   string `json:"reason"`
	Category string `json:"category"`
	Turn     uint64 `json:"turn"`
	At       int64  `json:"at"`
}

type cause struct {
	name     string
	says     string
	askFirst bool
}

type textCause struct {
	cause
	matches func(reason, model string) bool
}

var signedOut = cause{name: "signed-out", says: "figaro is signed out of the provider"}
var quotaSpent = cause{name: "quota-spent", says: "the provider's quota is spent"}
var windowUsedUp = cause{name: "rate-limited", says: "the provider's usage window is used up"}

var textCauses = []textCause{
	{cause{name: "held", says: "every Claude seat behind rou2 is held until its window resets"}, everyHopHeld},
	{cause{name: "minter", says: "the Claude seat rou2 tried last is signed out, and any others refused or are held"},
		exactly("rou2: rou2_error: upstream credential unavailable: minter sign-in needed (503)")},
	{cause{name: "userinfo", says: "rou2 refused figaro's token", askFirst: true},
		exactly("rou2: rou2_error: invalid token: userinfo refused the token: 401 {} (401)")},
	{cause{name: "expired", says: "figaro's rou2 token ran out and was not renewed", askFirst: true},
		exactly("rou2: rou2_error: token expired (401)")},
	{cause{name: "limit", says: "Claude refused for its rate limit through rou2", askFirst: true},
		exactly("rou2: rate_limit_error: This request would exceed your account's rate limit. Please try again later. (429)")},
}

func exactly(text string) func(string, string) bool {
	return func(reason, _ string) bool { return reason == text }
}

var heldHop = regexp.MustCompile(`\A[a-z0-9][a-z0-9.-]*=plan_rejected\z`)

func everyHopHeld(reason, model string) bool {
	if model == "" {
		return false
	}
	rest, ok := strings.CutPrefix(reason, "rou2: rou2_error: every hop of "+model+" is held or cannot meet the request: ")
	if !ok {
		return false
	}
	hops, ok := strings.CutSuffix(rest, " (429)")
	if !ok {
		return false
	}
	for hop := range strings.SplitSeq(hops, ",") {
		if !heldHop.MatchString(hop) {
			return false
		}
	}
	return true
}

func textNames() []string {
	names := make([]string, len(textCauses))
	for i, t := range textCauses {
		names[i] = t.name
	}
	return names
}

func checkTextNames(names []string) error {
	for _, n := range names {
		if !slices.Contains(textNames(), n) {
			return fmt.Errorf("no text named %q; known: %s", n, strings.Join(textNames(), ", "))
		}
	}
	return nil
}

func causeOf(f failure, provider, model string, texts []string) (cause, bool) {
	switch f.Category {
	case categoryAuth:
		return signedOut, true
	case categoryRate:
		return windowUsedUp, true
	case categoryText:
		if paymentRequired.MatchString(f.Reason) {
			return quotaSpent, true
		}
		if provider != rou2Provider {
			return cause{}, false
		}
		for _, t := range textCauses {
			if slices.Contains(texts, t.name) && t.matches(f.Reason, model) {
				return t.cause, true
			}
		}
	}
	return cause{}, false
}

var paymentRequired = regexp.MustCompile(`\A[a-z0-9-]+: [^\n]*(\(402\)|, status 402\)[^\n]*)\z|\Aresponses: the provider's quota is spent \([^\n]*\z`)

var refuser = regexp.MustCompile(`\A(?:no credential available; first strategy error: )?(anthropic|rou2|copilot|chatgpt|gemini)(?: \([^)\n]*\))?: `)

func refusedElsewhere(f failure, provider string) bool {
	named := refuser.FindStringSubmatch(f.Reason)
	return named != nil && named[1] != provider && !(named[1] == "anthropic" && provider == rou2Provider)
}

var quotaLike = regexp.MustCompile(`(?i)\b(401|402|403|429)\b|sign-in|signed in|quota|rate.?limit|credential|vault locked|credit balance|extra usage|spend(ing)? limit|billing`)

func looksLikeQuotaOrSignIn(f failure) bool {
	return f.Category == categoryAuth || f.Category == categoryRate || f.Category == categoryText && quotaLike.MatchString(f.Reason)
}
