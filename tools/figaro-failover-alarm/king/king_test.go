package king

import (
	"encoding/json"
	"os"
	"testing"
)

func TestTheKingHasAnswered(t *testing.T) {
	raw, err := os.ReadFile("testdata/answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name  string          `json:"name"`
		Turns json.RawMessage `json:"turns"`
		Board json.RawMessage `json:"board"`
		State string          `json:"state"`
		Want  string          `json:"want"`
		Found bool            `json:"found"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	words := map[State]string{Unread: "unread", Silent: "silent", Busy: "busy", Answered: "answered"}
	for _, r := range rows {
		b, err := ParseBoard(r.Board)
		if err != nil {
			t.Fatalf("%s: %v", r.Name, err)
		}
		got, err := Judge([]byte(`{"parts":`+string(r.Turns)+`}`), b, []byte(`[{"id":"other","state":"active"},{"id":"k","state":"`+r.State+`"}]`), "k", "fa-1")
		if err != nil || words[got.State] != r.Want || got.Found != r.Found {
			t.Errorf("%s: %s, found %v, %v; want %s, found %v", r.Name, words[got.State], got.Found, err, r.Want, r.Found)
		}
	}
}

func TestBoards(t *testing.T) {
	for _, r := range []struct {
		name, board string
		ok, failed  bool
	}{
		{"well", `{"system":{"provider":"p","model":"m"},"runtime":{"failure":{}}}`, true, false},
		{"no runtime", `{"system":{"provider":"p","model":"m"}}`, true, false},
		{"failed", `{"system":{"provider":"p","model":"m"},"runtime":{"failure":{"reason":"x","turn":4}}}`, true, true},
		{"runtime in another case, which any figaro may write on its own board", `{"system":{"provider":"p","model":"m"},"Runtime":{"failure":{"reason":"x","turn":4}}}`, true, false},
		{"no route", `{"system":{"provider":"p"}}`, false, false},
		{"no object", `[]`, false, false},
	} {
		b, err := ParseBoard([]byte(r.board))
		if (err == nil) != r.ok || (b.Failed != nil) != r.failed {
			t.Errorf("%s: %+v %v", r.name, b, err)
		}
	}
}

func TestOwnersEnv(t *testing.T) {
	got := OwnersEnv([]string{"A=1", "FIGARO_ARIA=x", "HERALD_SENDER_ID=y", "HERALD_TOKEN=z", "FIGARO_RUNTIME_DIR=/r"})
	if len(got) != 2 || got[0] != "A=1" || got[1] != "FIGARO_RUNTIME_DIR=/r" {
		t.Error(got)
	}
}
