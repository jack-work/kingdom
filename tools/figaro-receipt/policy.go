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
	statesNeedEvidence = []string{"done", "cancelled"}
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

type roleClasses map[string]string

const roleSeatsV = 1

func loadRoleClasses(path string) (roleClasses, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("role seats: %w", err)
	}
	var f struct {
		V     int `json:"v"`
		Roles map[string]struct {
			Seat string `json:"seat"`
		} `json:"roles"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("role seats %s: %w", path, err)
	}
	if f.V != roleSeatsV || f.Roles == nil {
		return nil, fmt.Errorf("role seats %s: not a v%d role seats file", path, roleSeatsV)
	}
	out := roleClasses{}
	for id, r := range f.Roles {
		if !formID.MatchString(id) {
			continue
		}
		out[id] = classOther
		if _, ok := stageOwners[r.Seat]; ok {
			out[id] = r.Seat
		}
	}
	return out, nil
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
