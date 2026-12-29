package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	indexKey     = "august_index"
	indexPointer = "august-index"
	indexPrefix  = "august-"
)

type indexEntry struct {
	Form      string   `json:"form"`
	Title     string   `json:"title"`
	Type      string   `json:"type"`
	State     string   `json:"state"`
	Priority  string   `json:"priority"`
	Parent    string   `json:"parent"`
	Children  []string `json:"children"`
	Blocks    bool     `json:"blocks"`
	After     []string `json:"after"`
	NotBefore string   `json:"not_before"`
	Answerer  string   `json:"answerer"`
	Comments  int      `json:"comments"`
	Until     string   `json:"until"`
	Holder    *struct {
		Role struct {
			Form string `json:"form"`
		} `json:"role"`
		Figaro string `json:"figaro"`
		Person string `json:"person"`
	} `json:"holder"`
}

func followIndexes(ctx context.Context, m *manifest, read func(context.Context, string) ([]byte, error)) []string {
	var problems []string
	watched := map[string]bool{}
	studiers := map[string][]string{}
	for _, q := range m.Queues {
		watched[q.Form] = true
		studiers[q.Owner] = append(studiers[q.Owner], q.Studiers...)
	}
	for _, s := range m.Roles {
		if !slices.Contains(s.Managed, "chartered.seat") || !exactFormID.MatchString(s.Form) {
			continue
		}
		q := queue{Name: indexPrefix + s.Name, Owner: s.Form, Studiers: studiers[s.Form]}
		raw, err := read(ctx, s.Form)
		var role map[string]json.RawMessage
		if err == nil {
			err = json.Unmarshal(raw, &role)
		}
		if err == nil {
			if role[indexPointer] == nil {
				continue
			}
			err = json.Unmarshal(role[indexPointer], &q.Form)
		}
		if err == nil && !exactFormID.MatchString(q.Form) {
			err = fmt.Errorf("%s is %q, no exact form id", indexPointer, q.Form)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("the index of %s %s: %v", s.Name, s.Form, err))
			q.lost = true
		} else if watched[q.Form] {
			problems = append(problems, fmt.Sprintf("the index of %s: form %s listed twice, skipped", s.Name, q.Form))
			continue
		}
		watched[q.Form] = true
		m.Queues = append(m.Queues, q)
	}
	return problems
}

func entriesOf(form map[string]json.RawMessage) (json.RawMessage, error) {
	if len(form[indexKey]) == 0 {
		return form["queue"], nil
	}
	var index struct {
		Issues map[string]json.RawMessage `json:"issues"`
	}
	if err := json.Unmarshal(form[indexKey], &index); err != nil {
		return nil, fmt.Errorf("%s does not read: %w", indexKey, err)
	}
	issues := map[string]indexEntry{}
	out := map[string]any{}
	for id, raw := range index.Issues {
		var e indexEntry
		if json.Unmarshal(raw, &e) != nil || e.Form == "" {
			out[id] = "unreadable"
			continue
		}
		issues[id] = e
	}
	for id, e := range issues {
		out[e.Form+"#"+id] = e.asQueued(issues)
	}
	return json.Marshal(out)
}

func (e indexEntry) asQueued(issues map[string]indexEntry) map[string]any {
	out := map[string]any{
		"title": e.Title, "kind": strings.ToLower(e.Type), "priority": strings.ToLower(e.Priority), "parent": e.Parent,
		"after": e.After, "not_before": e.NotBefore, "answerer": e.Answerer, "comments": e.Comments,
	}
	var waits []string
	for _, ref := range e.Children {
		_, id, _ := strings.Cut(ref, "#")
		if child, here := issues[id]; here && child.Blocks && child.State != "CLOSED" {
			waits = append(waits, ref)
		}
	}
	slices.Sort(waits)
	out["waits"] = waits
	switch {
	case e.State == "CLOSED":
		out["state"] = "done"
	case e.State == "NEW" && len(waits) > 0:
		out["state"] = "blocked"
	default:
		out["state"] = strings.ToLower(e.State)
	}
	if h := e.Holder; h != nil && e.State != "REVIEW" {
		claim := map[string]any{}
		for key, value := range map[string]string{"role": h.Role.Form, "aria": h.Figaro, "person": h.Person, "lease_until": e.Until} {
			if value != "" {
				claim[key] = value
			}
		}
		out["claimed_by"] = claim
	}
	return out
}
