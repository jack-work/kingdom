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

func loadRoleClasses(path string) (roleClasses, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("roles: %w", err)
	}
	var m struct {
		Roles []struct {
			Form, Seat string
			Managed    []string
		}
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("roles %s: %w", path, err)
	}
	out := roleClasses{}
	for _, r := range m.Roles {
		if !formID.MatchString(r.Form) || r.Seat == "" && !slices.Contains(r.Managed, "chartered.seat") {
			continue
		}
		out[r.Form] = classOther
		if _, ok := stageOwners[r.Seat]; ok {
			out[r.Form] = r.Seat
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
