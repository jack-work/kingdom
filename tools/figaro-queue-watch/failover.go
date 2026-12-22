package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	failoverSource = "failover"
	failoverSilent = 10 * time.Minute
	failoverSchema = 1
)

func (c *clock) judgeFailover(seen *summary, now time.Time) {
	if c.failover == "" {
		return
	}
	var s struct {
		Schema  int        `json:"schema"`
		CleanAt *time.Time `json:"clean_at"`
		Oldest  *time.Time `json:"oldest_line_at"`
		Mode    string     `json:"mode"`
		Paused  bool       `json:"paused"`
	}
	raw, err := os.ReadFile(filepath.Join(c.failover, "status.json"))
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	switch {
	case err != nil:
	case s.Schema != failoverSchema || s.Mode == "":
		err = fmt.Errorf("it is not schema %d with a mode", failoverSchema)
	case s.CleanAt != nil && s.CleanAt.Sub(now) > time.Minute:
		err = fmt.Errorf("its last clean run lies in the future")
	}
	seen.known[failoverSource] = err == nil
	if err != nil {
		c.log.Printf("the seat failover's status: %v", err)
		seen.Missing = append(seen.Missing, failoverSource)
		return
	}
	if s.CleanAt == nil || now.Sub(*s.CleanAt) > failoverSilent {
		seen.issue("silent", failoverSource, "run")
	}
	if s.Oldest != nil && now.Sub(*s.Oldest) > failoverSilent {
		seen.issue("undelivered", failoverSource, "lines")
	}
	if s.Paused {
		seen.issue("paused", failoverSource, "run")
	}
}
