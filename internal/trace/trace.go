// Package trace records, for every model call, the alias you asked for and the model
// the server says it served, and flags when the served model behind an alias changes.
package trace

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
)

// Record is one line of the trace file.
type Record struct {
	Time             time.Time `json:"time"`
	CaseID           string    `json:"case_id,omitempty"`
	Alias            string    `json:"alias"`
	ServedModel      string    `json:"served_model"`
	Fingerprint      string    `json:"fingerprint,omitempty"`
	LatencyMS        int64     `json:"latency_ms"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	ToolCalls        int       `json:"tool_calls"`
	Error            string    `json:"error,omitempty"`
	// Drift is set when ServedModel or Fingerprint differ from the previous record
	// for the same alias in this trace file.
	Drift *Change `json:"drift,omitempty"`
}

// Change describes a switch of the model behind an alias.
type Change struct {
	Alias           string    `json:"alias"`
	FromModel       string    `json:"from_model"`
	ToModel         string    `json:"to_model"`
	FromFingerprint string    `json:"from_fingerprint,omitempty"`
	ToFingerprint   string    `json:"to_fingerprint,omitempty"`
	LastSeen        time.Time `json:"last_seen"`
	FirstSeen       time.Time `json:"first_seen"`
}

func (c Change) String() string {
	s := fmt.Sprintf("alias %q: served model changed %q -> %q (last seen %s, first seen %s)",
		c.Alias, c.FromModel, c.ToModel, c.LastSeen.Format(time.RFC3339), c.FirstSeen.Format(time.RFC3339))
	if c.FromFingerprint != c.ToFingerprint {
		s += fmt.Sprintf("; fingerprint %q -> %q", c.FromFingerprint, c.ToFingerprint)
	}
	return s
}

type seen struct {
	model, fingerprint string
	at                 time.Time
}

// Completer is what the recorder wraps; *chat.Client satisfies it.
type Completer interface {
	Complete(ctx context.Context, req chat.Request) (*chat.Response, error)
}

// Recorder wraps a Completer and appends one Record per call to a JSONL file.
type Recorder struct {
	next Completer
	mu   sync.Mutex
	w    io.Writer
	f    *os.File
	last map[string]seen
	now  func() time.Time
	// OnDrift, if set, is called (under the recorder's lock) for every change detected.
	OnDrift func(Change)
}

// Open opens (or creates) a trace file and loads the last served model per alias from it,
// so drift is detected across runs and days, not only within one process.
func Open(path string, next Completer) (*Recorder, error) {
	r := &Recorder{next: next, last: map[string]seen{}, now: time.Now}
	if recs, err := ReadFile(path); err == nil {
		for _, rec := range recs {
			if rec.Error == "" {
				r.last[rec.Alias] = seen{rec.ServedModel, rec.Fingerprint, rec.Time}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	r.f, r.w = f, f
	return r, nil
}

// Close closes the trace file.
func (r *Recorder) Close() error {
	if r.f != nil {
		return r.f.Close()
	}
	return nil
}

// Complete forwards the request and records what was served.
func (r *Recorder) Complete(ctx context.Context, req chat.Request) (*chat.Response, error) {
	return r.CompleteCase(ctx, "", req)
}

// CompleteCase is Complete with an evaluation case id stored in the record.
func (r *Recorder) CompleteCase(ctx context.Context, caseID string, req chat.Request) (*chat.Response, error) {
	start := r.now()
	resp, err := r.next.Complete(ctx, req)
	rec := Record{Time: start.UTC(), CaseID: caseID, Alias: req.Model, LatencyMS: r.now().Sub(start).Milliseconds()}
	if err != nil {
		rec.Error = err.Error()
	} else {
		rec.ServedModel = resp.Model
		rec.Fingerprint = resp.SystemFingerprint
		rec.PromptTokens = resp.Usage.PromptTokens
		rec.CompletionTokens = resp.Usage.CompletionTokens
		for _, ch := range resp.Choices {
			rec.ToolCalls += len(ch.Message.ToolCalls)
		}
	}
	if werr := r.write(&rec); werr != nil && err == nil {
		err = werr
	}
	return resp, err
}

func (r *Recorder) write(rec *Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec.Error == "" {
		if prev, ok := r.last[rec.Alias]; ok && (prev.model != rec.ServedModel || prev.fingerprint != rec.Fingerprint) {
			c := Change{Alias: rec.Alias, FromModel: prev.model, ToModel: rec.ServedModel,
				FromFingerprint: prev.fingerprint, ToFingerprint: rec.Fingerprint, LastSeen: prev.at, FirstSeen: rec.Time}
			rec.Drift = &c
			if r.OnDrift != nil {
				r.OnDrift(c)
			}
		}
		r.last[rec.Alias] = seen{rec.ServedModel, rec.Fingerprint, rec.Time}
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = r.w.Write(append(b, '\n'))
	return err
}

// ReadFile reads a trace JSONL file.
func ReadFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, rec)
	}
	return out, sc.Err()
}

// Drift scans records in time order and returns every change of served model or
// fingerprint per alias. Failed calls are ignored.
func Drift(recs []Record) []Change {
	sorted := append([]Record(nil), recs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time.Before(sorted[j].Time) })
	last := map[string]seen{}
	var out []Change
	for _, rec := range sorted {
		if rec.Error != "" {
			continue
		}
		if prev, ok := last[rec.Alias]; ok && (prev.model != rec.ServedModel || prev.fingerprint != rec.Fingerprint) {
			out = append(out, Change{Alias: rec.Alias, FromModel: prev.model, ToModel: rec.ServedModel,
				FromFingerprint: prev.fingerprint, ToFingerprint: rec.Fingerprint, LastSeen: prev.at, FirstSeen: rec.Time})
		}
		last[rec.Alias] = seen{rec.ServedModel, rec.Fingerprint, rec.Time}
	}
	return out
}

// Served returns, per alias, the set of served models seen and how many calls each got.
func Served(recs []Record) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, rec := range recs {
		if rec.Error != "" {
			continue
		}
		if out[rec.Alias] == nil {
			out[rec.Alias] = map[string]int{}
		}
		out[rec.Alias][rec.ServedModel]++
	}
	return out
}
