package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const deadBus = "unix:path=/nonexistent"

var isolatedDirs = []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"}

func isolate() (string, error) {
	root, err := os.MkdirTemp("", "figaro-receipt-home-")
	if err != nil {
		return "", err
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			os.Unsetenv(k)
		}
	}
	home := filepath.Join(root, "home")
	os.Setenv("HOME", home)
	for _, k := range isolatedDirs {
		dir := filepath.Join(root, strings.ToLower(k))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return root, err
		}
		os.Setenv(k, dir)
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return root, err
	}
	os.Setenv("TMPDIR", tmp)
	os.Setenv("DBUS_SESSION_BUS_ADDRESS", deadBus)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return root, err
	}
	gitconfig := "[user]\n\tname = t\n\temail = t@t\n[commit]\n\tgpgsign = false\n[init]\n\tdefaultBranch = main\n"
	return root, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o600)
}

type captainsLogCanary struct {
	dir, head string
	status    []string
}

func watchCaptainsLog(realHome string) *captainsLogCanary {
	c := &captainsLogCanary{dir: filepath.Join(realHome, ".captains-log")}
	head, err := c.git("rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	status, err := c.git("--no-optional-locks", "status", "--porcelain", "-uall")
	if err != nil {
		return nil
	}
	c.head, c.status = head, strings.Split(status, "\n")
	return c
}

func (c *captainsLogCanary) git(args ...string) (string, error) {
	if len(args) > 0 && args[0] == "--no-optional-locks" {
		args = append([]string{args[0], "-C", c.dir}, args[1:]...)
	} else {
		args = append([]string{"-C", c.dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = withoutGitOverrides(os.Environ())
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func archiveTrace(s string) bool {
	return strings.Contains(s, "queue-archive-") || strings.HasPrefix(s, "queue archive:")
}

func (c *captainsLogCanary) check() []string {
	var harm []string
	head, err := c.git("rev-parse", "HEAD")
	if err != nil {
		return []string{"HEAD unreadable after the tests: " + err.Error()}
	}
	if head != c.head {
		if _, err := c.git("merge-base", "--is-ancestor", c.head, head); err != nil {
			harm = append(harm, fmt.Sprintf("HEAD moved from %s to %s, not forward", c.head, head))
		}
		log, _ := c.git("log", "--format=%s", "--name-only", c.head+".."+head)
		for line := range strings.SplitSeq(log, "\n") {
			if archiveTrace(line) {
				harm = append(harm, "commit since the tests began carries an archive: "+line)
			}
		}
	}
	status, err := c.git("--no-optional-locks", "status", "--porcelain", "-uall")
	if err != nil {
		return append(harm, "status unreadable after the tests: "+err.Error())
	}
	for line := range strings.SplitSeq(status, "\n") {
		if !slices.Contains(c.status, line) && archiveTrace(line) {
			harm = append(harm, "worktree gained an archive: "+line)
		}
	}
	return harm
}

func throwawayArchive(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	return dir
}

type archiveState struct {
	head, status string
	files        []string
}

func snapshotArchive(t *testing.T, dir string) archiveState {
	t.Helper()
	var s archiveState
	git := func(args ...string) string {
		out, _ := exec.Command("git", append([]string{"--no-optional-locks", "-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out))
	}
	s.head, s.status = git("rev-parse", "-q", "--verify", "HEAD"), git("status", "--porcelain", "-uall")
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if err == nil && path != dir {
			rel, _ := filepath.Rel(dir, path)
			s.files = append(s.files, rel)
		}
		return nil
	})
	return s
}

func (s archiveState) same(o archiveState) bool {
	return s.head == o.head && s.status == o.status && slices.Equal(s.files, o.files)
}

func TestTheTestsRunIsolated(t *testing.T) {
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			t.Fatalf("an inherited git override reached the tests: %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	root := filepath.Dir(os.Getenv("HOME"))
	for _, k := range append([]string{"HOME", "TMPDIR"}, isolatedDirs...) {
		if v := os.Getenv(k); !strings.HasPrefix(v, root+string(os.PathSeparator)) || !strings.Contains(root, "figaro-receipt-home-") {
			t.Fatalf("%s=%s is outside the throwaway root %s", k, v, root)
		}
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != deadBus {
		t.Fatal("the session bus is reachable from the tests")
	}
}

func TestAnArchiveStateNeedsAnExplicitArchive(t *testing.T) {
	f := loadFixture(t)
	decoy := filepath.Join(os.Getenv("HOME"), ".captains-log")
	if out, err := exec.Command("git", "init", "-q", decoy).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	before := snapshotArchive(t, decoy)
	for _, state := range statesNeedArchive {
		store := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, "verified")}
		var stdout, stderr bytes.Buffer
		reads := 0
		code := run([]string{"--form", f.FormID, "--seats", f.roles, "--entry", entry, "--stage", "closed", "--event", "e2", "--due", "none", "--evidence", "2026/12/20/x-closed.md", "--state", state},
			&stdout, &stderr, f.env("lead"), f.policy(), func() time.Time { return f.Now }, func(string) figaro { reads++; return store })
		if code != exitUsage || reads != 0 || !strings.Contains(stderr.String(), "needs --archive") {
			t.Fatalf("--state %s with no --archive: %d, %d reads, %q", state, code, reads, stderr.String())
		}
	}
	if !snapshotArchive(t, decoy).same(before) {
		t.Fatal("the old default archive path was written")
	}
}

func TestAnInheritedGitDirCannotRedirectTheArchive(t *testing.T) {
	f := loadFixture(t)
	decoy := throwawayArchive(t)
	before := snapshotArchive(t, decoy)
	archive := throwawayArchive(t)
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(decoy, ".git", "index"))
	store := &memForm{ID: f.FormID, Ver: f.Version, Form: f.form(t, "verified")}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--form", f.FormID, "--seats", f.roles, "--archive", archive, "--entry", entry, "--stage", "closed", "--event", "e2", "--due", "none", "--evidence", "2026/12/20/x-closed.md", "--state", "done"},
		&stdout, &stderr, f.env("lead"), f.policy(), func() time.Time { return f.Now }, func(string) figaro { return store })
	if code != exitDone {
		t.Fatalf("%d %q", code, stderr.String())
	}
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		os.Unsetenv(k)
	}
	if !snapshotArchive(t, decoy).same(before) {
		t.Fatal("the archive followed GIT_DIR into another repository")
	}
	name := archiveName(request{form: f.FormID, entry: entry, event: "e2"}, f.Now.UTC())
	if log, _ := exec.Command("git", "-C", archive, "log", "--format=%s", "--", name).Output(); !strings.HasPrefix(string(log), "queue archive:") {
		t.Fatalf("the named archive holds no commit of %s", name)
	}
}
