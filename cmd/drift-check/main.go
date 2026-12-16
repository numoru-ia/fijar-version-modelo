// Command drift-check reads a trace file and reports which model actually served each
// alias, and every time that changed. It exits 1 if the model behind an alias changed
// (or differs from -expect), so it can run on a schedule or in CI.
//
//	drift-check -trace trace.jsonl -expect deepseek-flash=demo-flash-a
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/numoru-ia/fijar-version-modelo/internal/trace"
)

func main() {
	path := flag.String("trace", "trace.jsonl", "trace JSONL written by eval-run or your own recorder")
	expect := flag.String("expect", "", "alias=model pairs, comma separated: fail if the last served model differs")
	flag.Parse()

	recs, err := trace.ReadFile(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "drift-check:", err)
		os.Exit(2)
	}
	served := trace.Served(recs)
	aliases := make([]string, 0, len(served))
	for a := range served {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	for _, a := range aliases {
		var parts []string
		for m, n := range served[a] {
			parts = append(parts, fmt.Sprintf("%s (%d calls)", m, n))
		}
		sort.Strings(parts)
		fmt.Printf("alias %s served by: %s\n", a, strings.Join(parts, ", "))
	}

	failed := false
	for _, c := range trace.Drift(recs) {
		fmt.Println("DRIFT:", c)
		failed = true
	}
	if *expect != "" {
		last := map[string]string{}
		for _, r := range recs {
			if r.Error == "" {
				last[r.Alias] = r.ServedModel
			}
		}
		for _, pair := range strings.Split(*expect, ",") {
			a, m, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok {
				fmt.Fprintf(os.Stderr, "drift-check: bad -expect %q\n", pair)
				os.Exit(2)
			}
			if got, seen := last[a]; !seen {
				fmt.Printf("EXPECT: alias %s never called\n", a)
				failed = true
			} else if got != m {
				fmt.Printf("EXPECT: alias %s last served by %s, expected %s\n", a, got, m)
				failed = true
			}
		}
	}
	if failed {
		os.Exit(1)
	}
	fmt.Println("no drift")
}
