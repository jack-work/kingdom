package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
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
	stageReview:     {stageFrozen, stageBuilding, stageClosed},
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
	classEdge:       {stageOrdered},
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
		Cross []string `json:"cross_regiment"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("role seats %s: %w", path, err)
	}
	if f.V != roleSeatsV || f.Roles == nil {
		return nil, fmt.Errorf("role seats %s: not a v%d role seats file", path, roleSeatsV)
	}
	s := &seating{class: roleClasses{}, regiment: map[string]string{}, cross: map[string]bool{}, alias: map[string]string{}}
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
