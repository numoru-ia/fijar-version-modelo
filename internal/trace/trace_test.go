package trace

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
	"github.com/numoru-ia/fijar-version-modelo/internal/mock"
)

func TestRecordsServedModelAndDetectsDriftAcrossRuns(t *testing.T) {
	m := mock.New(map[string]string{"deepseek-flash": "demo-flash-a"}, nil)
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	client := &chat.Client{BaseURL: srv.URL + "/v1"}
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	req := chat.Request{Model: "deepseek-flash", Messages: []chat.Message{{Role: "user", Content: "ping"}}}

	r1, err := Open(path, client)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r1.Complete(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	r1.Close()

	// The provider moves the alias; a new process (another day) opens the same trace.
	m.SetAlias("deepseek-flash", "demo-flash-b")
	r2, err := Open(path, client)
	if err != nil {
		t.Fatal(err)
	}
	var live []Change
	r2.OnDrift = func(c Change) { live = append(live, c) }
	if _, err := r2.CompleteCase(context.Background(), "case-1", req); err != nil {
		t.Fatal(err)
	}
	r2.Close()

	if len(live) != 1 || live[0].FromModel != "demo-flash-a" || live[0].ToModel != "demo-flash-b" {
		t.Fatalf("live drift: %+v", live)
	}
	recs, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("records = %d", len(recs))
	}
	last := recs[2]
	if last.Alias != "deepseek-flash" || last.ServedModel != "demo-flash-b" || last.CaseID != "case-1" || last.Drift == nil || last.Fingerprint == "" {
		t.Fatalf("last record: %+v", last)
	}
	ch := Drift(recs)
	if len(ch) != 1 || ch[0].String() == "" {
		t.Fatalf("Drift: %+v", ch)
	}
	if s := Served(recs)["deepseek-flash"]; s["demo-flash-a"] != 2 || s["demo-flash-b"] != 1 {
		t.Fatalf("Served: %v", s)
	}
}

type failing struct{}

func (failing) Complete(context.Context, chat.Request) (*chat.Response, error) {
	return nil, errors.New("boom")
}

func TestErrorsRecordedButIgnoredForDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	r, err := Open(path, failing{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Complete(context.Background(), chat.Request{Model: "x"}); err == nil {
		t.Fatal("want error")
	}
	r.Close()
	recs, _ := ReadFile(path)
	if len(recs) != 1 || recs[0].Error == "" {
		t.Fatalf("recs: %+v", recs)
	}
	if len(Drift(recs)) != 0 || len(Served(recs)) != 0 {
		t.Fatal("errors must not count as served models")
	}
}
