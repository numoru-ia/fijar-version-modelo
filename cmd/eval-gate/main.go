// Command eval-gate compares a candidate evaluation run with a baseline run on the
// same cases and exits non-zero if the candidate must not replace the baseline.
//
//	eval-gate -baseline baseline.jsonl -candidate candidate.jsonl -max-drop 0
//
// Exit codes: 0 pass, 1 blocked, 2 usage or input error.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/numoru-ia/fijar-version-modelo/internal/gate"
)

func main() {
	base := flag.String("baseline", "", "baseline results JSONL")
	cand := flag.String("candidate", "", "candidate results JSONL")
	maxDrop := flag.Float64("max-drop", 0, "largest allowed pass-rate drop, in percentage points")
	maxLat := flag.Float64("max-latency-increase", 0, "largest allowed mean latency increase (0.25 = +25%); 0 disables")
	maxTok := flag.Float64("max-token-increase", 0, "largest allowed mean token increase (0.25 = +25%); 0 disables")
	flag.Parse()
	if *base == "" || *cand == "" {
		fmt.Fprintln(os.Stderr, "eval-gate: -baseline and -candidate are required")
		os.Exit(2)
	}
	b, err := gate.ReadFile(*base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval-gate:", err)
		os.Exit(2)
	}
	c, err := gate.ReadFile(*cand)
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval-gate:", err)
		os.Exit(2)
	}
	rep, err := gate.Compare(b, c, gate.Options{MaxPassRateDrop: *maxDrop, MaxLatencyIncrease: *maxLat, MaxTokenIncrease: *maxTok})
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval-gate:", err)
		os.Exit(2)
	}
	fmt.Print(rep)
	if !rep.OK() {
		os.Exit(1)
	}
}
