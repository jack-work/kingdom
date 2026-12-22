package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	ingestURL       = "https://scope-ingest.kelliher.info/v1/logs"
	clockHeader     = "Figscope-Clock"
	clockAckHeader  = "Clock-Applied-Through"
	clockStream     = "merlin"
	requestByteMax  = 2 << 20
	tenantAllowance = 16
	rowOverhead     = 64
	replyReadMax    = 64 << 10
	tokenTimeout    = 20 * time.Second
	tokenOutMax     = 16 << 10
	tokenErrMax     = 512
	postTimeout     = 30 * time.Second
	replyQuoteMax   = 200
	ackQuoteMax     = 100
	epochMax        = 64
	tokenMark       = "[token]"
)

var bearerValue = regexp.MustCompile(`(?i)bearer\s+\S+`)

func quotable(text, secret string, clipped bool, limit int) string {
	if secret != "" {
		text = strings.ReplaceAll(text, secret, tokenMark)
	}
	words := strings.Fields(bearerValue.ReplaceAllString(text, "Bearer "+tokenMark))
	if clipped && len(words) > 0 {
		words = words[:len(words)-1]
	}
	return cut(strings.Join(words, " "), limit)
}

type clockRecord struct {
	kind  string
	seq   int64
	id    string
	tns   int64
	body  string
	epoch string
}

func eventRecord(t transition) clockRecord {
	raw, _ := json.Marshal(t)
	sum := sha256.Sum256(raw)
	return clockRecord{kind: "event", seq: t.Seq, id: hex.EncodeToString(sum[:16]), tns: t.At.UnixNano(), body: string(raw), epoch: t.Epoch}
}

func snapshotRecord(s *snapshot) clockRecord {
	raw, _ := json.Marshal(s)
	return clockRecord{kind: "snapshot", seq: s.Seq, tns: s.CompletedAt.UnixNano(), body: string(raw), epoch: s.Epoch}
}

func (r clockRecord) attrs() map[string]any {
	a := map[string]any{"clock.stream": clockStream, "clock.epoch": r.epoch, "clock.seq": r.seq, "clock.kind": r.kind}
	if r.kind == "event" {
		a["clock.event_id"] = r.id
	}
	return a
}

func (r clockRecord) measure() int {
	raw, _ := json.Marshal(map[string]any{"body": r.body, "attrs": r.attrs(), "t_ns": r.tns})
	return len(raw)
}

func (r clockRecord) rowBytes() int {
	return tenantAllowance + len(clockStream) + len(r.epoch) + len(r.id) + r.measure() + rowOverhead
}

type otlpValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
}

type otlpAttr struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpLog struct {
	TimeUnixNano string     `json:"timeUnixNano"`
	Body         otlpValue  `json:"body"`
	Attributes   []otlpAttr `json:"attributes"`
}

func str(s string) otlpValue { return otlpValue{StringValue: &s} }

func (r clockRecord) otlp() otlpLog {
	seq := strconv.FormatInt(r.seq, 10)
	attrs := []otlpAttr{
		{Key: "clock.stream", Value: str(clockStream)},
		{Key: "clock.epoch", Value: str(r.epoch)},
		{Key: "clock.seq", Value: otlpValue{IntValue: &seq}},
		{Key: "clock.kind", Value: str(r.kind)},
	}
	if r.kind == "event" {
		attrs = append(attrs, otlpAttr{Key: "clock.event_id", Value: str(r.id)})
	}
	return otlpLog{TimeUnixNano: strconv.FormatInt(r.tns, 10), Body: str(r.body), Attributes: attrs}
}

func clockBody(host string, snap *snapshot, batch []transition) ([]byte, int, error) {
	var recs []clockRecord
	for _, t := range batch {
		recs = append(recs, eventRecord(t))
	}
	if snap != nil {
		recs = append(recs, snapshotRecord(snap))
	}
	if len(recs) > requestRecordMax {
		return nil, 0, fmt.Errorf("%d records, figscope takes at most %d", len(recs), requestRecordMax)
	}
	var logs []otlpLog
	for _, r := range recs {
		if n := r.measure(); n > recordByteMax {
			return nil, 0, fmt.Errorf("%s %d measures %d bytes, figscope takes at most %d", r.kind, r.seq, n, recordByteMax)
		}
		logs = append(logs, r.otlp())
	}
	doc := map[string]any{"resourceLogs": []any{map[string]any{
		"resource":  map[string]any{"attributes": []otlpAttr{{Key: "host.name", Value: str(host)}}},
		"scopeLogs": []any{map[string]any{"scope": map[string]any{"name": "figaro-clock-deliver"}, "logRecords": logs}},
	}}}
	raw, err := json.Marshal(doc)
	return raw, len(recs), err
}

type httpSink struct {
	url    string
	host   string
	token  func(context.Context) (string, error)
	client *http.Client
}

func newHTTPSink(url, host string, token func(context.Context) (string, error)) *httpSink {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &httpSink{url: url, host: host, token: token, client: &http.Client{
		Transport:     tr,
		Timeout:       postTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *httpSink) Send(ctx context.Context, snap *snapshot, batch []transition) (position, error) {
	body, _, err := clockBody(s.host, snap, batch)
	if err != nil {
		return position{}, err
	}
	tok, err := s.token(ctx)
	if err != nil {
		return position{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return position{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(clockHeader, "v1")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Close = true
	resp, err := s.client.Do(req)
	if err != nil {
		return position{}, fmt.Errorf("not delivered: %s", quotable(err.Error(), tok, false, lastErrorMax))
	}
	defer resp.Body.Close()
	reply, readErr := io.ReadAll(io.LimitReader(resp.Body, replyReadMax))
	if resp.StatusCode/100 != 2 {
		return position{}, &refusal{status: resp.StatusCode, retry: retryAfter(resp.Header.Get("Retry-After"), time.Now()), msg: quotable(string(reply), tok, readErr != nil || len(reply) == replyReadMax, replyQuoteMax)}
	}
	return parseAck(resp.Header.Values(clockAckHeader), tok)
}

func parseAck(vals []string, tok string) (position, error) {
	if len(vals) != 1 {
		return position{}, fmt.Errorf("not delivered: %d %s headers on a 2xx, want exactly one", len(vals), clockAckHeader)
	}
	epoch, seq, ok := strings.Cut(vals[0], " ")
	n, err := strconv.ParseInt(seq, 10, 64)
	if !ok || epoch == "" || len(epoch) > epochMax || strings.Contains(epoch, tok) || err != nil || n < 0 || strconv.FormatInt(n, 10) != seq {
		return position{}, fmt.Errorf("not delivered: %s %q is not \"<epoch> <seq>\"", clockAckHeader, quotable(vals[0], tok, false, ackQuoteMax))
	}
	return position{Epoch: epoch, Seq: n}, nil
}

func retryAfter(v string, now time.Time) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	switch {
	case n > int64(math.MaxInt64/time.Second) && (err == nil || errors.Is(err, strconv.ErrRange)):
		return math.MaxInt64
	case err == nil:
		return time.Duration(max(n, 0)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

type capped struct {
	buf   bytes.Buffer
	max   int
	extra bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if room := c.max - c.buf.Len(); n > room {
		c.extra = true
		p = p[:max(room, 0)]
	}
	c.buf.Write(p)
	return n, nil
}

func tokenCommand(command string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if strings.TrimSpace(command) == "" {
			return "", errors.New("no token command")
		}
		ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
		defer cancel()
		var out, errOut capped
		out.max, errOut.max = tokenOutMax, tokenErrMax
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
		cmd.Stdout, cmd.Stderr = &out, &errOut
		cmd.WaitDelay = 2 * time.Second
		err := cmd.Run()
		stderr := quotable(errOut.buf.String(), strings.TrimSpace(out.buf.String()), errOut.extra, tokenErrMax)
		switch {
		case err != nil:
			return "", fmt.Errorf("token command failed, nothing sent: %v; stderr %q", err, stderr)
		case out.extra:
			return "", fmt.Errorf("token command printed more than %d bytes, nothing sent", tokenOutMax)
		}
		tok := strings.TrimSpace(out.buf.String())
		if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
			return "", errors.New("token command printed no single token, nothing sent")
		}
		return tok, nil
	}
}
