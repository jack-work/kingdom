package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A fault takes a guard away, so a test must be harmless without the guards
// it tests. It is, if nothing alive can be reached from where it runs.
func aliveWithinReach() string {
	for _, name := range []string{"figaro", "hush", "herald", "systemctl"} {
		if path, err := exec.LookPath(name); err == nil {
			return name + " is on PATH: " + path
		}
	}
	for _, name := range []string{"FIGARO_ARIA", "FIGARO_RUNTIME_DIR", "HUSH_SOCKET", "DBUS_SESSION_BUS_ADDRESS"} {
		if os.Getenv(name) != "" {
			return name + " is set"
		}
	}
	for _, dir := range []string{os.Getenv("XDG_RUNTIME_DIR"), fmt.Sprintf("/run/user/%d", os.Getuid())} {
		for _, name := range []string{"figaro", "hush", "bus"} {
			if dir == "" {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return filepath.Join(dir, name) + " is there"
			}
		}
	}
	links, err := net.Interfaces()
	if err != nil {
		return "the network cannot be read: " + err.Error()
	}
	for _, link := range links {
		if link.Flags&net.FlagLoopback == 0 && link.Flags&net.FlagUp != 0 {
			return "the network is there: " + link.Name
		}
	}
	return ""
}

func behindTheWall() {
	if hole := aliveWithinReach(); hole != "" {
		fmt.Fprintln(os.Stderr, "these tests run behind a wall only, and "+hole)
		os.Exit(97)
	}
}

func TestEachHoleInTheWallIsSeen(t *testing.T) {
	for _, name := range []string{"FIGARO_ARIA", "FIGARO_RUNTIME_DIR", "HUSH_SOCKET", "DBUS_SESSION_BUS_ADDRESS"} {
		t.Setenv(name, "")
	}
	made := t.TempDir()
	os.WriteFile(filepath.Join(made, "figaro"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	for _, hole := range [][2]string{{"PATH", made}, {"FIGARO_ARIA", "x"}, {"FIGARO_RUNTIME_DIR", made}, {"HUSH_SOCKET", "x"}, {"DBUS_SESSION_BUS_ADDRESS", "x"}, {"XDG_RUNTIME_DIR", made}} {
		t.Run(hole[0], func(t *testing.T) {
			if found := aliveWithinReach(); found != "" {
				t.Fatal(found)
			}
			t.Setenv(hole[0], hole[1])
			if aliveWithinReach() == "" {
				t.Error("not seen")
			}
		})
	}
}

func TestMain(m *testing.M) {
	behindTheWall()
	os.Exit(m.Run())
}
