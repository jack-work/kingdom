package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

const (
	stagePosted     = "posted"
	stageClaimed    = "claimed"
	stageBuilding   = "building"
	stageReview     = "review"
	stageFrozen     = "frozen"
	stageAuthorized = "authorized"
	stageOrdered    = "ordered"
	stageRunning    = "running"
	stageLive       = "live"
	stageVerified   = "verified"
	stageStopped    = "stopped"
	stageRolledBack = "rolled_back"
	stageClosed     = "closed"
)

const stateClaimed = "claimed"

const (
	classLead       = "lead"
	classStrategist = "strategist"
	classKing       = "king"
	classEdge       = "edge"
	classExecutor   = "executor"
	classKnight     = "knight"
	classInspector  = "inspector"
	classOther      = "other"
)

var (
	terminalStages     = []string{stageClosed}
	stagesNeedEvidence = []string{stageLive, stageVerified, stageStopped, stageRolledBack, stageClosed}
	statesNeedArchive  = []string{"done", "cancelled"}
	contractStates     = []string{"posted", stateClaimed, "blocked", "review", "done", "cancelled"}
)

type policy struct {
	writes  bool
	movesTo map[string][]string
	next    map[string][]string
}

var handOffs = map[string][]string{
	"":              {stagePosted, stageClaimed},
	stagePosted:     {stageClaimed, stageClosed},
	stageClaimed:    {stageBuilding, stagePosted, stageClosed},
	stageBuilding:   {stageReview, stageClosed},
	stageReview:     {stageFrozen, stageBuilding, stageVerified, stageClosed},
	stageFrozen:     {stageAuthorized, stageBuilding, stageClosed},
	stageAuthorized: {stageOrdered, stageClosed},
	stageOrdered:    {stageRunning, stageClosed},
	stageRunning:    {stageLive, stageStopped, stageRolledBack},
	stageLive:       {stageVerified, stageStopped, stageRolledBack},
	stageVerified:   {stageClosed},
	stageStopped:    {stageClosed},
	stageRolledBack: {stageClosed},
	stageClosed:     nil,
}

var stageOwners = map[string][]string{
	classLead:       {stagePosted, stageClaimed, stageClosed},
	classStrategist: {stageBuilding, stageReview, stageFrozen},
	classKing:       {stageAuthorized},
	classEdge:       {stageOrdered, stageRunning, stageLive, stageStopped, stageRolledBack},
	classExecutor:   {stageRunning, stageLive, stageStopped, stageRolledBack},
	classKnight:     {stageVerified},
	classInspector:  nil,
}

var livePolicy = policy{writes: false, movesTo: stageOwners, next: handOffs}

const roleSeatsV = 1

type roleClasses map[string]string

type seating struct {
	class    roleClasses
	regiment map[string]string
	cross    map[string]bool
	alias    map[string]string
	targets  map[string]designation
	ordinary ordinaryWork
}

type ordinaryWork struct {
	Kinds  []string          `json:"kinds"`
	Queues map[string]string `json:"queues"`
}

type order struct {
	owner, kind string
	targeted    bool
	history     ownerHistory
}

type designation struct {
	Target   string `json:"target,omitempty"`
	Executor string `json:"executor_role,omitempty"`
	Verifier string `json:"verifier_role,omitempty"`
}

var (
	deployStages      = []string{stageOrdered, stageRunning, stageLive, stageVerified}
	enteredDeployment = []string{stageAuthorized, stageOrdered, stageRunning, stageLive}
)

func (s *seating) designate(req request, rec record, recs []record, ordinary bool) (designation, error) {
	d := req.designation
	if rec.Stage == stageAuthorized && rec.Type == typeMove {
		want, ok := s.targets[d.Target]
		switch {
		case d.Target == "" || d.Executor == "" || d.Verifier == "":
			return d, fmt.Errorf("stage %s needs --target, --executor and --verifier", stageAuthorized)
		case !ok:
			return d, fmt.Errorf("target %q has no declared policy in the role seats file", d.Target)
		case d.Executor == req.by.Role || d.Verifier == req.by.Role:
			return d, fmt.Errorf("role %s may not designate itself", req.by.Role)
		case d != want:
			return d, fmt.Errorf("target %s designates executor %s and verifier %s", d.Target, want.Executor, want.Verifier)
		}
		return d, nil
	}
	var authorized *record
	for i := range recs {
		if r := recs[i]; r.Attempt != rec.Attempt {
			authorized = nil
		} else if r.Stage == stageAuthorized && r.Type == typeMove {
			authorized = &recs[i]
		}
	}
	if authorized == nil {
		if d != (designation{}) {
			return d, fmt.Errorf("a designation is recorded only at stage %s", stageAuthorized)
		}
		if slices.Contains(deployStages, rec.Stage) && !ordinary {
			return d, fmt.Errorf("stage %s needs the designation an authorized receipt records; attempt %d has none", rec.Stage, rec.Attempt)
		}
		return d, nil
	}
	fixed := authorized.designation
	switch {
	case d != (designation{}) && d != fixed:
		return d, fmt.Errorf("the designation is fixed at r%d: target %s, executor %s, verifier %s", authorized.Rev, fixed.Target, fixed.Executor, fixed.Verifier)
	case rec.Stage == stageOrdered && rec.Owner != fixed.Executor:
		return d, fmt.Errorf("stage %s hands to the designated executor %s", stageOrdered, fixed.Executor)
	case rec.Stage == stageLive && rec.Owner != fixed.Verifier:
		return d, fmt.Errorf("stage %s hands to the designated verifier %s", stageLive, fixed.Verifier)
	case rec.Stage == stageRunning && rec.Type == typeMove && req.by.Role != fixed.Executor:
		return d, fmt.Errorf("only the designated executor %s moves to %s", fixed.Executor, stageRunning)
	case rec.Stage == stageVerified && rec.Type == typeMove && req.by.Role != fixed.Verifier:
		return d, fmt.Errorf("only the designated verifier %s moves to %s", fixed.Verifier, stageVerified)
	}
	return fixed, nil
}

func (s *seating) ordinaryQueueRegiment(form string) string {
	if r, ok := s.ordinary.Queues[form]; ok {
		return r
	}
	hit, n := "", 0
	for id, r := range s.ordinary.Queues {
		if len(form) == 9 && strings.HasPrefix(id, form) {
			hit, n = r, n+1
		}
	}
	if n != 1 {
		return ""
	}
	return hit
}

func (s *seating) verifyOrdinary(form string, o order, assigned, by string, recs []record) error {
	regiment := s.regiment[assigned]
	switch {
	case regiment == "" || s.ordinaryQueueRegiment(form) != regiment:
		return fmt.Errorf("ordinary work is verified only on its owner regiment's handoff queue, and %s is not that queue", form)
	case !slices.Contains(s.ordinary.Kinds, o.kind):
		return fmt.Errorf("ordinary work is verified only for an ordinary kind (%s), not kind %q", strings.Join(s.ordinary.Kinds, "|"), o.kind)
	case o.targeted:
		return errors.New("an entry with a target is deployment work, verified only by its designated verifier")
	}
	for _, r := range recs {
		if r.designation != (designation{}) || slices.Contains(enteredDeployment, r.Stage) {
			return fmt.Errorf("r%d at %s put this entry on the deployment path; only its designated verifier verifies it", r.Rev, r.Stage)
		}
	}
	if s.class[by] != classKnight || s.regiment[by] != regiment {
		return fmt.Errorf("ordinary work is verified by the knight of regiment %s; role %s is not", regiment, by)
	}
	return nil
}

func loadRoleSeats(path string) (*seating, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("role seats: %w", err)
	}
	var f struct {
		V     int `json:"v"`
		Roles map[string]struct {
			Seat     string `json:"seat"`
			Regiment string `json:"regiment"`
			Name     string `json:"name"`
			Title    string `json:"title"`
		} `json:"roles"`
		Cross    []string     `json:"cross_regiment"`
		Ordinary ordinaryWork `json:"ordinary"`
		Targets  map[string]struct {
			Executor string `json:"executor"`
			Verifier string `json:"verifier"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("role seats %s: %w", path, err)
	}
	if f.V != roleSeatsV || f.Roles == nil {
		return nil, fmt.Errorf("role seats %s: not a v%d role seats file", path, roleSeatsV)
	}
	s := &seating{class: roleClasses{}, regiment: map[string]string{}, cross: map[string]bool{}, alias: map[string]string{}, targets: map[string]designation{}, ordinary: f.Ordinary}
	for name, t := range f.Targets {
		s.targets[name] = designation{Target: name, Executor: t.Executor, Verifier: t.Verifier}
	}
	taken := map[string]bool{}
	for id, r := range f.Roles {
		if !formID.MatchString(id) {
			continue
		}
		s.class[id] = classOther
		if _, ok := stageOwners[r.Seat]; ok {
			s.class[id] = r.Seat
		}
		s.regiment[id] = r.Regiment
		for _, a := range slices.Compact([]string{r.Name, r.Title}) {
			if a == "" {
				continue
			}
			if taken[a] {
				delete(s.alias, a)
				continue
			}
			taken[a] = true
			s.alias[a] = id
		}
	}
	for _, id := range f.Cross {
		s.cross[id] = true
	}
	return s, nil
}

func (s *seating) resolve(owner string) (string, bool) {
	if _, ok := s.class[owner]; ok {
		return owner, true
	}
	id, ok := s.alias[owner]
	return id, ok
}

func (s *seating) sameOwner(a, b string) bool {
	x, okA := s.resolve(a)
	y, okB := s.resolve(b)
	return a == b || okA && okB && x == y
}

func (s *seating) mayOwnNext(assigned, next string) bool {
	if next == assigned || s.cross[next] {
		return true
	}
	r := s.regiment[assigned]
	return r != "" && s.regiment[next] == r
}

func knownStage(s string) bool {
	_, ok := handOffs[s]
	return ok && s != ""
}

func (p policy) mayMove(classes roleClasses, role, from, to string) bool {
	class, ok := classes[role]
	return ok && slices.Contains(p.next[from], to) && slices.Contains(p.movesTo[class], to)
}

func (p policy) mayRenew(classes roleClasses, role, stage string) bool {
	class, ok := classes[role]
	return ok && !slices.Contains(terminalStages, stage) && slices.Contains(p.movesTo[class], stage)
}
