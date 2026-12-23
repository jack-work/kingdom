package king

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

const shownTurns = "20"

type Figaro struct {
	Bin    string
	Caller string
	Limit  time.Duration
}

type Failure struct {
	Reason   string `json:"reason"`
	Category string `json:"category"`
	Turn     uint64 `json:"turn"`
}

type Board struct {
	Provider string
	Model    string
	Effort   json.RawMessage
	Budget   json.RawMessage
	Failed   *Failure
}

type State int

const (
	Unread State = iota
	Silent
	Busy
	Answered
)

type Reading struct {
	State State
	Found bool
}

type Gone struct {
	Err      error
	Output   string
	TimedOut bool
}

func (g *Gone) Error() string { return fmt.Sprintf("%v: %s", g.Err, g.Output) }

func Run(ctx context.Context, limit time.Duration, caller, stdin, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(OwnersEnv(os.Environ()), "FIGARO_CALLER="+caller, "FIGARO_NO_SELF_SPAWN=1")
	cmd.Stdin = strings.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, &Gone{Err: err, Output: strings.TrimSpace(stderr.String()), TimedOut: ctx.Err() != nil}
	}
	return out, nil
}

func OwnersEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"FIGARO_ARIA", "FIGARO_TROUPE", "FIGARO_CALLER", "FIGARO_NO_SELF_SPAWN"}, name) || strings.HasPrefix(name, "HERALD_")
	})
}

func (f Figaro) Ask(ctx context.Context, args ...string) ([]byte, error) {
	out, err := Run(ctx, f.Limit, f.Caller, "", f.Bin, args...)
	if err != nil {
		return nil, fmt.Errorf("figaro %s: %w", args[0], err)
	}
	return out, nil
}

func object(raw json.RawMessage) map[string]json.RawMessage {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil {
		return nil
	}
	return o
}

func (f Figaro) Holder(ctx context.Context, role string) (string, error) {
	raw, err := f.Ask(ctx, "form", "show", "--id", role, "-j")
	if err != nil {
		return "", err
	}
	form := object(raw)
	if form == nil {
		return "", errors.New("the role's form is no object")
	}
	var id string
	if held := form["target-aria"]; len(held) > 0 && json.Unmarshal(held, &id) != nil {
		return "", errors.New("the role's target-aria is no text")
	}
	return id, nil
}

func (f Figaro) Board(ctx context.Context, id string) (Board, error) {
	raw, err := f.Ask(ctx, "form", "show", "--id", id, "-j")
	if err != nil {
		return Board{}, err
	}
	return ParseBoard(raw)
}

func ParseBoard(raw []byte) (Board, error) {
	var b Board
	top := object(raw)
	system := object(top["system"])
	if json.Unmarshal(system["provider"], &b.Provider) != nil || json.Unmarshal(system["model"], &b.Model) != nil || b.Provider == "" || b.Model == "" {
		return Board{}, errors.New("the board names no route")
	}
	b.Effort, b.Budget = system["thinking_effort"], system["thinking_budget"]
	record := object(top["runtime"])["failure"]
	if len(record) == 0 || string(record) == "null" || len(object(record)) == 0 {
		return b, nil
	}
	b.Failed = &Failure{}
	if err := json.Unmarshal(record, b.Failed); err != nil {
		return Board{}, fmt.Errorf("the failure record: %w", err)
	}
	return b, nil
}

func (f Figaro) Send(ctx context.Context, id, text string) error {
	_, err := f.Ask(ctx, "send", "-f", "--id", id, "--", text)
	return err
}

func (f Figaro) Landed(ctx context.Context, id, key string) (bool, error) {
	queued, err := f.Ask(ctx, "queue", "ls", "--id", id, "-j")
	if err != nil {
		return false, err
	}
	if bytes.Contains(queued, []byte(key)) {
		return true, nil
	}
	said, err := f.Listen(ctx, id, key)
	return said.Found, err
}

func (f Figaro) Listen(ctx context.Context, id, key string) (Reading, error) {
	turns, err := f.Ask(ctx, "show", id, "-n", shownTurns, "-j")
	if err != nil {
		return Reading{}, err
	}
	board, err := f.Board(ctx, id)
	if err != nil {
		return Reading{}, err
	}
	arias, err := f.Ask(ctx, "list", "-j")
	if err != nil {
		return Reading{}, err
	}
	return Judge(turns, board, arias, id, key)
}

type node struct {
	Type     string `json:"type"`
	Markdown string `json:"markdown"`
}

type turn struct {
	Inquiry string `json:"inquiry"`
	Sealed  bool   `json:"sealed"`
	Nodes   []node `json:"nodes"`
}

func (t turn) endsWell() bool {
	return t.Sealed && len(t.Nodes) > 0 && t.Nodes[len(t.Nodes)-1].Type == "prose"
}

func (t turn) holds(key string) bool {
	return strings.Contains(t.Inquiry, key) || slices.ContainsFunc(t.Nodes, func(n node) bool { return n.Type == "steering" && strings.Contains(n.Markdown, key) })
}

func Turns(raw []byte) ([]turn, error) {
	var shown struct {
		Parts []turn `json:"parts"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil {
		return nil, fmt.Errorf("figaro show: %w", err)
	}
	return shown.Parts, nil
}

func EndedWell(raw []byte) (bool, error) {
	turns, err := Turns(raw)
	return err == nil && len(turns) > 0 && turns[len(turns)-1].endsWell(), err
}

func Judge(turns []byte, board Board, arias []byte, id, key string) (Reading, error) {
	parts, err := Turns(turns)
	if err != nil {
		return Reading{}, err
	}
	at := -1
	for i, t := range parts {
		if t.holds(key) {
			at = i
		}
	}
	read := Reading{Found: at >= 0}
	if read.Found && board.Failed == nil && slices.ContainsFunc(parts[at:], turn.endsWell) {
		read.State = Answered
		return read, nil
	}
	var rows []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(arias, &rows); err != nil {
		return read, fmt.Errorf("figaro list: %w", err)
	}
	for _, r := range rows {
		if r.ID == id && r.State != "idle" && r.State != "dormant" {
			read.State = Busy
			return read, nil
		}
	}
	if read.Found {
		read.State = Silent
	}
	return read, nil
}
