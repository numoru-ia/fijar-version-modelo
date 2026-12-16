// Package gate compares an evaluation run on a candidate model with a baseline run
// on the same cases, and decides whether the candidate may replace the baseline.
package gate

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Result is one evaluated case.
type Result struct {
	ID          string `json:"id"`
	Pass        bool   `json:"pass"`
	MustPass    bool   `json:"must_pass,omitempty"`
	ServedModel string `json:"served_model,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	Tokens      int    `json:"tokens"`
	ToolCalls   int    `json:"tool_calls"`
	Detail      string `json:"detail,omitempty"`
}

// Options are the gate thresholds.
type Options struct {
	// MaxPassRateDrop is the largest allowed drop in pass rate, in percentage points.
	MaxPassRateDrop float64
	// MaxLatencyIncrease and MaxTokenIncrease are relative limits on the mean (0.25 = +25%).
	// Zero disables the check.
	MaxLatencyIncrease float64
	MaxTokenIncrease   float64
}

// Summary aggregates one run.
type Summary struct {
	Cases         int
	Passed        int
	PassRate      float64 // percent
	MeanLatencyMS float64
	MeanTokens    float64
	MeanToolCalls float64
	Models        []string
}

// Report is the gate's decision.
type Report struct {
	Baseline, Candidate Summary
	Regressions         []string // cases that passed on baseline and fail on candidate
	Fixed               []string // cases that failed on baseline and pass on candidate
	Failures            []string // reasons the gate blocks
}

// OK reports whether the candidate may be promoted.
func (r Report) OK() bool { return len(r.Failures) == 0 }

// String renders a short human report.
func (r Report) String() string {
	var b strings.Builder
	line := func(name string, s Summary) {
		fmt.Fprintf(&b, "%-9s %d/%d pass (%.1f%%), mean latency %.0f ms, mean tokens %.0f, mean tool calls %.2f, served by %s\n",
			name, s.Passed, s.Cases, s.PassRate, s.MeanLatencyMS, s.MeanTokens, s.MeanToolCalls, strings.Join(s.Models, ", "))
	}
	line("baseline", r.Baseline)
	line("candidate", r.Candidate)
	if len(r.Regressions) > 0 {
		fmt.Fprintf(&b, "regressions: %s\n", strings.Join(r.Regressions, ", "))
	}
	if len(r.Fixed) > 0 {
		fmt.Fprintf(&b, "fixed: %s\n", strings.Join(r.Fixed, ", "))
	}
	if r.OK() {
		b.WriteString("GATE: PASS\n")
	} else {
		b.WriteString("GATE: BLOCK\n")
		for _, f := range r.Failures {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	}
	return b.String()
}

// ReadFile reads a JSONL results file.
func ReadFile(path string) ([]Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Result
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		var r Result
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if r.ID == "" {
			return nil, fmt.Errorf("%s:%d: result without id", path, n)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// Compare runs the gate. Both runs must cover exactly the same case ids: comparing
// different case sets would hide a regression.
func Compare(baseline, candidate []Result, o Options) (Report, error) {
	bm, err := index(baseline, "baseline")
	if err != nil {
		return Report{}, err
	}
	cm, err := index(candidate, "candidate")
	if err != nil {
		return Report{}, err
	}
	var missing, extra []string
	for id := range bm {
		if _, ok := cm[id]; !ok {
			missing = append(missing, id)
		}
	}
	for id := range cm {
		if _, ok := bm[id]; !ok {
			extra = append(extra, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return Report{}, fmt.Errorf("case sets differ: missing in candidate %v, only in candidate %v", missing, extra)
	}
	if len(bm) == 0 {
		return Report{}, fmt.Errorf("no cases")
	}

	rep := Report{Baseline: summarize(baseline), Candidate: summarize(candidate)}
	ids := make([]string, 0, len(bm))
	for id := range bm {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		b, c := bm[id], cm[id]
		switch {
		case b.Pass && !c.Pass:
			rep.Regressions = append(rep.Regressions, id)
		case !b.Pass && c.Pass:
			rep.Fixed = append(rep.Fixed, id)
		}
		if (b.MustPass || c.MustPass) && !c.Pass {
			rep.Failures = append(rep.Failures, fmt.Sprintf("must-pass case %q fails on candidate", id))
		}
	}
	if drop := rep.Baseline.PassRate - rep.Candidate.PassRate; drop > o.MaxPassRateDrop {
		rep.Failures = append(rep.Failures, fmt.Sprintf("pass rate drops %.1f points (limit %.1f)", drop, o.MaxPassRateDrop))
	}
	if o.MaxLatencyIncrease > 0 && rep.Baseline.MeanLatencyMS > 0 {
		if inc := rep.Candidate.MeanLatencyMS/rep.Baseline.MeanLatencyMS - 1; inc > o.MaxLatencyIncrease {
			rep.Failures = append(rep.Failures, fmt.Sprintf("mean latency +%.0f%% (limit +%.0f%%)", inc*100, o.MaxLatencyIncrease*100))
		}
	}
	if o.MaxTokenIncrease > 0 && rep.Baseline.MeanTokens > 0 {
		if inc := rep.Candidate.MeanTokens/rep.Baseline.MeanTokens - 1; inc > o.MaxTokenIncrease {
			rep.Failures = append(rep.Failures, fmt.Sprintf("mean tokens +%.0f%% (limit +%.0f%%)", inc*100, o.MaxTokenIncrease*100))
		}
	}
	return rep, nil
}

func index(rs []Result, name string) (map[string]Result, error) {
	m := make(map[string]Result, len(rs))
	for _, r := range rs {
		if _, dup := m[r.ID]; dup {
			return nil, fmt.Errorf("%s: duplicate case id %q", name, r.ID)
		}
		m[r.ID] = r
	}
	return m, nil
}

func summarize(rs []Result) Summary {
	s := Summary{Cases: len(rs)}
	models := map[string]bool{}
	for _, r := range rs {
		if r.Pass {
			s.Passed++
		}
		s.MeanLatencyMS += float64(r.LatencyMS)
		s.MeanTokens += float64(r.Tokens)
		s.MeanToolCalls += float64(r.ToolCalls)
		if r.ServedModel != "" {
			models[r.ServedModel] = true
		}
	}
	if s.Cases > 0 {
		n := float64(s.Cases)
		s.PassRate = 100 * float64(s.Passed) / n
		s.MeanLatencyMS /= n
		s.MeanTokens /= n
		s.MeanToolCalls /= n
	}
	for m := range models {
		s.Models = append(s.Models, m)
	}
	sort.Strings(s.Models)
	if len(s.Models) == 0 {
		s.Models = []string{"(not recorded)"}
	}
	return s
}
