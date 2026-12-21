package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type archive struct{ dir string }

type archived struct {
	V        int             `json:"v"`
	Form     string          `json:"form"`
	Entry    string          `json:"entry"`
	Receipts []record        `json:"receipts"`
	Closing  archivedClosing `json:"closing"`
}

type archivedClosing struct {
	Event    string   `json:"event"`
	Stage    string   `json:"stage"`
	By       writer   `json:"by"`
	Owner    string   `json:"owner"`
	Evidence []string `json:"evidence"`
	State    string   `json:"state"`
}

func archiveName(req request, day time.Time) string {
	return filepath.Join(day.Format("2006/01/02"), fmt.Sprintf("queue-archive-%s-%s-%s.json", strings.TrimPrefix(req.form, "@"), req.entry, req.event))
}

func (a archive) keep(ctx context.Context, req request, recs []record, now time.Time) error {
	if a.dir == "" {
		return errors.New("--archive names no captains-log checkout")
	}
	body, err := json.MarshalIndent(archived{V: 1, Form: req.form, Entry: req.entry, Receipts: append([]record{}, recs...),
		Closing: archivedClosing{Event: req.event, Stage: req.stage, By: req.by, Owner: req.owner, Evidence: req.evidence, State: req.state}}, "", " ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := a.checkout(ctx); err != nil {
		return err
	}
	name := archiveName(req, now)
	path := filepath.Join(a.dir, name)
	old, err := os.ReadFile(path)
	switch {
	case err == nil && !bytes.Equal(old, body):
		return fmt.Errorf("archive %s already holds other content", name)
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return fmt.Errorf("archive: %w", err)
		}
	case err != nil:
		return fmt.Errorf("archive: %w", err)
	}
	if _, err := a.git(ctx, "add", "--", name); err != nil {
		return err
	}
	if pending, err := a.git(ctx, "status", "--porcelain", "--", name); err != nil || pending == "" {
		return err
	}
	if _, err := a.git(ctx, "commit", "-q", "-m", fmt.Sprintf("queue archive: %s %s %s", req.form, req.entry, req.state), "--", name); err != nil {
		return err
	}
	if pending, err := a.git(ctx, "status", "--porcelain", "--", name); err != nil || pending != "" {
		return cmp.Or(err, fmt.Errorf("archive %s is not committed", name))
	}
	return nil
}

func (a archive) checkout(ctx context.Context) error {
	top, err := a.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("archive: %s is not a git checkout", a.dir)
	}
	want, err := filepath.EvalSymlinks(a.dir)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	if got, err := filepath.EvalSymlinks(top); err != nil || filepath.Clean(got) != filepath.Clean(want) {
		return fmt.Errorf("archive: %s is not the top of its git checkout", a.dir)
	}
	return nil
}

func (a archive) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", a.dir}, args...)...)
	cmd.Env = withoutGitOverrides(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg, _, _ := strings.Cut(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()), "\n")
		return "", fmt.Errorf("archive: git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(string(out)), nil
}

func withoutGitOverrides(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
}
