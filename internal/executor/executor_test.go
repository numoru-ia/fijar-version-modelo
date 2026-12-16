package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
)

const policyJSON = `{"tools":{
  "get_order":{"kind":"read"},
  "create_order":{"kind":"write","key_fields":["customer","sku","qty"]},
  "send_email":{"kind":"write","key_fields":["to","subject"]}}}`

type fakeStore struct {
	mu      sync.Mutex
	orders  []string
	emails  int
	reads   atomic.Int64
	active  atomic.Int64
	maxConc atomic.Int64
}

func (s *fakeStore) handlers() map[string]Handler {
	track := func() func() {
		n := s.active.Add(1)
		for {
			m := s.maxConc.Load()
			if n <= m || s.maxConc.CompareAndSwap(m, n) {
				break
			}
		}
		return func() { s.active.Add(-1) }
	}
	return map[string]Handler{
		"get_order": func(context.Context, json.RawMessage) (string, error) {
			defer track()()
			time.Sleep(20 * time.Millisecond)
			s.reads.Add(1)
			return `{"status":"pending"}`, nil
		},
		"create_order": func(context.Context, json.RawMessage) (string, error) {
			defer track()()
			time.Sleep(5 * time.Millisecond)
			s.mu.Lock()
			defer s.mu.Unlock()
			id := fmt.Sprintf("ORD-%d", len(s.orders)+1)
			s.orders = append(s.orders, id)
			return `{"order_id":"` + id + `"}`, nil
		},
		"send_email": func(context.Context, json.RawMessage) (string, error) {
			defer track()()
			s.mu.Lock()
			defer s.mu.Unlock()
			s.emails++
			return `{"sent":true}`, nil
		},
	}
}

func call(id, name, args string) chat.ToolCall {
	return chat.ToolCall{ID: id, Type: "function", Function: chat.FunctionCall{Name: name, Arguments: args}}
}

func newExec(t *testing.T, s *fakeStore) *Executor {
	t.Helper()
	p, err := ParsePolicy([]byte(policyJSON))
	if err != nil {
		t.Fatal(err)
	}
	e := &Executor{Policy: p, Handlers: s.handlers(), Ledger: NewMemoryLedger()}
	if err := e.Check(); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestParallelDuplicateOrderCreatedOnce(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	outs := e.Run(context.Background(), []chat.ToolCall{
		call("c1", "create_order", `{"customer":"ACME","sku":"SKU-1","qty":2}`),
		call("c2", "create_order", `{"qty":2,"sku":"SKU-1","customer":"ACME","note":"retry"}`),
	})
	if len(s.orders) != 1 {
		t.Fatalf("orders created = %d, want 1", len(s.orders))
	}
	if !outs[0].Executed || outs[0].Deduplicated {
		t.Fatalf("first call: %+v", outs[0])
	}
	if outs[1].Executed || !outs[1].Deduplicated || outs[1].Result != outs[0].Result {
		t.Fatalf("second call should reuse the first result: %+v", outs[1])
	}
	if outs[0].Key != outs[1].Key {
		t.Fatalf("keys differ: %s vs %s", outs[0].Key, outs[1].Key)
	}
}

func TestParallelDuplicateEmailSentOnce(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	e.Run(context.Background(), []chat.ToolCall{
		call("c1", "send_email", `{"to":"buyer@example.com","subject":"Order ORD-1","body":"a"}`),
		call("c2", "send_email", `{"to":"buyer@example.com","subject":"Order ORD-1","body":"b"}`),
	})
	if s.emails != 1 {
		t.Fatalf("emails sent = %d, want 1", s.emails)
	}
}

func TestDedupAcrossTurns(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	args := `{"customer":"ACME","sku":"SKU-1","qty":2}`
	e.Run(context.Background(), []chat.ToolCall{call("c1", "create_order", args)})
	out := e.Run(context.Background(), []chat.ToolCall{call("c9", "create_order", args)})
	if len(s.orders) != 1 || !out[0].Deduplicated {
		t.Fatalf("orders=%d out=%+v", len(s.orders), out[0])
	}
}

func TestDifferentOrdersBothRun(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	e.Run(context.Background(), []chat.ToolCall{
		call("c1", "create_order", `{"customer":"ACME","sku":"SKU-1","qty":2}`),
		call("c2", "create_order", `{"customer":"ACME","sku":"SKU-1","qty":3}`),
	})
	if len(s.orders) != 2 {
		t.Fatalf("orders = %d, want 2", len(s.orders))
	}
}

func TestExplicitIdempotencyKeyWins(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	e.Run(context.Background(), []chat.ToolCall{
		call("c1", "create_order", `{"customer":"ACME","sku":"SKU-1","qty":2,"idempotency_key":"k1"}`),
		call("c2", "create_order", `{"customer":"ACME","sku":"SKU-1","qty":2,"idempotency_key":"k2"}`),
	})
	if len(s.orders) != 2 {
		t.Fatalf("explicit keys k1/k2 are different operations; orders = %d", len(s.orders))
	}
}

func TestReadsConcurrentWritesSerialized(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	calls := []chat.ToolCall{
		call("r1", "get_order", `{"id":"1"}`),
		call("r2", "get_order", `{"id":"2"}`),
		call("r3", "get_order", `{"id":"3"}`),
		call("r4", "get_order", `{"id":"4"}`),
	}
	e.Run(context.Background(), calls)
	if s.maxConc.Load() < 2 {
		t.Fatalf("reads never overlapped")
	}

	s2 := &fakeStore{}
	e2 := newExec(t, s2)
	var ws []chat.ToolCall
	for i := range 5 {
		ws = append(ws, call(fmt.Sprint("w", i), "create_order", fmt.Sprintf(`{"customer":"C%d","sku":"S","qty":1}`, i)))
	}
	outs := e2.Run(context.Background(), ws)
	if s2.maxConc.Load() != 1 {
		t.Fatalf("writes overlapped: max concurrency %d", s2.maxConc.Load())
	}
	for i, o := range outs {
		want := fmt.Sprintf(`{"order_id":"ORD-%d"}`, i+1)
		if o.Result != want {
			t.Fatalf("write %d result %s, want %s (order not preserved)", i, o.Result, want)
		}
	}
}

func TestUnknownToolAndBadArgs(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	outs := e.Run(context.Background(), []chat.ToolCall{
		call("x", "delete_everything", `{}`),
		call("y", "create_order", `not json`),
		call("z", "create_order", `{"customer":"ACME"}`),
	})
	for _, o := range outs {
		if o.Error == "" || o.Executed {
			t.Fatalf("expected rejection: %+v", o)
		}
	}
	if len(s.orders) != 0 {
		t.Fatal("nothing should have been written")
	}
	msgs := Messages(outs)
	if len(msgs) != 3 || msgs[0].Role != "tool" || msgs[0].ToolCallID != "x" {
		t.Fatalf("messages: %+v", msgs)
	}
	var v map[string]string
	if err := json.Unmarshal([]byte(msgs[0].Content), &v); err != nil || v["error"] == "" {
		t.Fatalf("error message not JSON: %q", msgs[0].Content)
	}
}

func TestFailedWriteNotRecorded(t *testing.T) {
	s := &fakeStore{}
	e := newExec(t, s)
	fail := true
	e.Handlers["create_order"] = func(ctx context.Context, a json.RawMessage) (string, error) {
		if fail {
			return "", fmt.Errorf("upstream 503")
		}
		return s.handlers()["create_order"](ctx, a)
	}
	args := `{"customer":"ACME","sku":"SKU-1","qty":2}`
	out := e.Run(context.Background(), []chat.ToolCall{call("a", "create_order", args)})
	if out[0].Error == "" {
		t.Fatal("expected failure")
	}
	fail = false
	out = e.Run(context.Background(), []chat.ToolCall{call("b", "create_order", args)})
	if out[0].Error != "" || out[0].Deduplicated || len(s.orders) != 1 {
		t.Fatalf("retry after failure should run: %+v orders=%d", out[0], len(s.orders))
	}
}

func TestPolicyValidation(t *testing.T) {
	bad := []string{
		`{}`,
		`{"tools":{"a":{"kind":"maybe"}}}`,
		`{"tools":{"a":{"kind":"read","key_fields":["x"]}}}`,
		`not json`,
	}
	for _, b := range bad {
		if _, err := ParsePolicy([]byte(b)); err == nil {
			t.Errorf("policy %s should be rejected", b)
		}
	}
	e := &Executor{Policy: Policy{Tools: map[string]ToolPolicy{"a": {Kind: Read}}}, Handlers: map[string]Handler{}}
	if e.Check() == nil {
		t.Error("missing handler should fail Check")
	}
}
