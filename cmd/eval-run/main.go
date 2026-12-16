// Command eval-run runs evaluation cases against an OpenAI-compatible endpoint, records
// every call in a trace (requested alias and served model) and writes one result per
// case as JSONL, ready for eval-gate.
//
//	eval-run -base-url http://127.0.0.1:8090/v1 -model deepseek-flash \
//	  -cases examples/cases.jsonl -trace out/trace.jsonl -out out/baseline.jsonl
//
// The API key, if the endpoint needs one, is read from the FVM_API_KEY environment
// variable. It is never written to the trace or the results.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
	"github.com/numoru-ia/fijar-version-modelo/internal/gate"
	"github.com/numoru-ia/fijar-version-modelo/internal/trace"
)

type evalCase struct {
	ID       string `json:"id"`
	Prompt   string `json:"prompt"`
	Expect   string `json:"expect"`
	MustPass bool   `json:"must_pass,omitempty"`
}

func main() {
	baseURL := flag.String("base-url", "http://127.0.0.1:8090/v1", "OpenAI-compatible base URL")
	model := flag.String("model", "", "model name or alias to call")
	casesPath := flag.String("cases", "examples/cases.jsonl", "cases JSONL: id, prompt, expect (exact answer), must_pass")
	tracePath := flag.String("trace", "trace.jsonl", "trace file (appended)")
	outPath := flag.String("out", "results.jsonl", "results file (overwritten)")
	flag.Parse()
	if *model == "" {
		log.Fatal("eval-run: -model is required")
	}

	cases, err := readCases(*casesPath)
	if err != nil {
		log.Fatal(err)
	}
	client := &chat.Client{BaseURL: *baseURL, APIKey: os.Getenv("FVM_API_KEY")}
	rec, err := trace.Open(*tracePath, client)
	if err != nil {
		log.Fatal(err)
	}
	defer rec.Close()
	rec.OnDrift = func(c trace.Change) { log.Printf("DRIFT: %s", c) }

	out, err := os.OpenFile(*outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	passed := 0
	for _, c := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		start := time.Now()
		resp, err := rec.CompleteCase(ctx, c.ID, chat.Request{Model: *model, Messages: []chat.Message{{Role: "user", Content: c.Prompt}}})
		cancel()
		r := gate.Result{ID: c.ID, MustPass: c.MustPass, LatencyMS: time.Since(start).Milliseconds()}
		if err != nil {
			r.Detail = "error: " + err.Error()
		} else {
			got := ""
			if len(resp.Choices) > 0 {
				got = strings.TrimSpace(resp.Choices[0].Message.Content)
				r.ToolCalls = len(resp.Choices[0].Message.ToolCalls)
			}
			r.ServedModel = resp.Model
			r.Tokens = resp.Usage.TotalTokens
			r.Pass = got == c.Expect
			if !r.Pass {
				r.Detail = fmt.Sprintf("want %q, got %q", c.Expect, got)
			}
		}
		if r.Pass {
			passed++
		}
		if err := enc.Encode(r); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Printf("%s: %d/%d cases pass -> %s\n", *model, passed, len(cases), *outPath)
}

func readCases(path string) ([]evalCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []evalCase
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var c evalCase
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if c.ID == "" || seen[c.ID] {
			return nil, fmt.Errorf("%s:%d: missing or duplicate id", path, n)
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	return out, sc.Err()
}
