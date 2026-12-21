package main

import "slices"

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
	classZapador    = "zapador"
	classKnight     = "knight"
)

var (
	terminalStages     = []string{stageClosed}
	stagesNeedEvidence = []string{stageLive, stageVerified, stageStopped, stageRolledBack, stageClosed}
	statesNeedEvidence = []string{"done", "cancelled"}
)

type policy struct {
	classOf map[string]string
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
	classZapador:    {stageRunning, stageLive, stageStopped, stageRolledBack},
	classKnight:     {stageVerified},
}

var livePolicy = policy{classOf: map[string]string{}, movesTo: stageOwners, next: handOffs}

func knownStage(s string) bool {
	_, ok := handOffs[s]
	return ok && s != ""
}

func (p policy) mayMove(role, from, to string) bool {
	class, ok := p.classOf[role]
	return ok && slices.Contains(p.next[from], to) && slices.Contains(p.movesTo[class], to)
}

func (p policy) mayRenew(role, stage string) bool {
	class, ok := p.classOf[role]
	return ok && !slices.Contains(terminalStages, stage) && slices.Contains(p.movesTo[class], stage)
}
