package mock

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
)

func TestAliasSwitchAndRegression(t *testing.T) {
	s := New(map[string]string{"flash": "m-a"}, []string{"m-b"})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	c := &chat.Client{BaseURL: srv.URL + "/v1"}
	req := chat.Request{Model: "flash", Messages: []chat.Message{{Role: "user", Content: "extract: 42"}}}
	r, err := c.Complete(context.Background(), req)
	if err != nil || r.Model != "m-a" || r.Choices[0].Message.Content != `{"value":"42"}` {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	resp, err := http.Post(srv.URL+"/admin/alias", "application/json", bytes.NewBufferString(`{"alias":"flash","model":"m-b"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("set alias: %v %v", resp, err)
	}
	resp.Body.Close()
	r, _ = c.Complete(context.Background(), req)
	if r.Model != "m-b" || !strings.HasPrefix(r.Choices[0].Message.Content, "Sure!") {
		t.Fatalf("after switch: %+v", r)
	}
	if _, err := c.Complete(context.Background(), chat.Request{Model: "nope", Messages: req.Messages}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown model: %v", err)
	}
}

func TestParallelToolCalls(t *testing.T) {
	s := New(map[string]string{"flash": "m-a"}, nil)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	c := &chat.Client{BaseURL: srv.URL + "/v1"}
	r, err := c.Complete(context.Background(), chat.Request{Model: "flash",
		Tools:    []chat.Tool{{Type: "function", Function: []byte(`{"name":"create_order"}`)}},
		Messages: []chat.Message{{Role: "user", Content: "order for ACME two"}}})
	if err != nil {
		t.Fatal(err)
	}
	calls := r.Choices[0].Message.ToolCalls
	if len(calls) != 4 || r.Choices[0].FinishReason != "tool_calls" || calls[2].ID == calls[3].ID {
		t.Fatalf("calls: %+v", calls)
	}
	if !strings.Contains(calls[2].Function.Arguments, `"ACME"`) {
		t.Fatalf("customer not parsed: %s", calls[2].Function.Arguments)
	}
}

func TestBadRequests(t *testing.T) {
	s := New(map[string]string{"flash": "m-a"}, nil)
	h := s.Handler()
	for _, body := range []string{`nope`, `{"model":"flash","messages":[]}`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != 400 {
			t.Errorf("%s: code %d", body, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/alias", strings.NewReader(`{}`)))
	if rec.Code != 400 {
		t.Errorf("empty alias: %d", rec.Code)
	}
	if _, err := ParseAliases("a=b,bad"); err == nil {
		t.Error("bad alias list accepted")
	}
}
