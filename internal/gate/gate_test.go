package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func res(id string, pass bool) Result { return Result{ID: id, Pass: pass, LatencyMS: 100, Tokens: 50} }

func TestPassWhenEqual(t *testing.T) {
	b := []Result{res("a", true), res("b", true), res("c", false)}
	rep, err := Compare(b, b, Options{})
	if err != nil || !rep.OK() {
		t.Fatalf("rep=%v err=%v", rep, err)
	}
}

func TestBlockOnDrop(t *testing.T) {
	b := []Result{res("a", true), res("b", true), res("c", true), res("d", true)}
	c := []Result{res("a", true), res("b", false), res("c", true), res("d", true)}
	rep, err := Compare(b, c, Options{MaxPassRateDrop: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() || len(rep.Regressions) != 1 || rep.Regressions[0] != "b" {
		t.Fatalf("want block with regression b: %v", rep)
	}
	// a 25-point drop is allowed with a 30-point limit
	if rep, _ := Compare(b, c, Options{MaxPassRateDrop: 30}); !rep.OK() {
		t.Fatalf("should pass with 30pt limit: %v", rep)
	}
}

func TestMustPassBlocksEvenWithinThreshold(t *testing.T) {
	b := []Result{{ID: "a", Pass: true, MustPass: true}, res("b", false)}
	c := []Result{{ID: "a", Pass: false, MustPass: true}, res("b", true)}
	rep, _ := Compare(b, c, Options{MaxPassRateDrop: 100})
	if rep.OK() || !strings.Contains(strings.Join(rep.Failures, ";"), "must-pass") {
		t.Fatalf("must-pass failure should block: %v", rep)
	}
	if len(rep.Fixed) != 1 || rep.Fixed[0] != "b" {
		t.Fatalf("fixed: %v", rep.Fixed)
	}
}

func TestCaseSetsMustMatch(t *testing.T) {
	if _, err := Compare([]Result{res("a", true)}, []Result{res("b", true)}, Options{}); err == nil {
		t.Fatal("different case sets must be an error")
	}
	if _, err := Compare([]Result{res("a", true), res("a", true)}, []Result{res("a", true)}, Options{}); err == nil {
		t.Fatal("duplicate ids must be an error")
	}
	if _, err := Compare(nil, nil, Options{}); err == nil {
		t.Fatal("empty runs must be an error")
	}
}

func TestLatencyAndTokens(t *testing.T) {
	b := []Result{{ID: "a", Pass: true, LatencyMS: 100, Tokens: 100}}
	c := []Result{{ID: "a", Pass: true, LatencyMS: 200, Tokens: 110}}
	rep, _ := Compare(b, c, Options{MaxLatencyIncrease: 0.5, MaxTokenIncrease: 0.2})
	if rep.OK() || len(rep.Failures) != 1 || !strings.Contains(rep.Failures[0], "latency") {
		t.Fatalf("latency should block, tokens should not: %v", rep.Failures)
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "r.jsonl")
	os.WriteFile(p, []byte(`{"id":"a","pass":true,"served_model":"m1"}`+"\n\n"+`{"id":"b","pass":false}`+"\n"), 0o600)
	rs, err := ReadFile(p)
	if err != nil || len(rs) != 2 || !rs[0].Pass || rs[0].ServedModel != "m1" {
		t.Fatalf("rs=%v err=%v", rs, err)
	}
	os.WriteFile(p, []byte(`{"pass":true}`+"\n"), 0o600)
	if _, err := ReadFile(p); err == nil {
		t.Fatal("result without id must fail")
	}
	rep, _ := Compare([]Result{{ID: "a", Pass: true, ServedModel: "m1"}}, []Result{{ID: "a", Pass: true, ServedModel: "m2"}}, Options{})
	if !strings.Contains(rep.String(), "served by m2") || !strings.Contains(rep.String(), "GATE: PASS") {
		t.Fatalf("report: %s", rep)
	}
}
