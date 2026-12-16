// Command tool-demo asks the model for one turn with tools, receives several tool calls
// at once (the mock includes the same order twice) and runs them against a fictitious
// in-memory store, either through the executor (reads in parallel, writes serialized and
// deduplicated) or naively (-naive: every call runs, concurrently).
//
//	tool-demo -base-url http://127.0.0.1:8090/v1 -model deepseek-flash -policy examples/policy.json
//
// It prints a JSON summary with the number of orders created.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
	"github.com/numoru-ia/fijar-version-modelo/internal/executor"
)

type store struct {
	mu     sync.Mutex
	orders []string
}

func (s *store) handlers() map[string]executor.Handler {
	return map[string]executor.Handler{
		"get_customer": func(_ context.Context, args json.RawMessage) (string, error) {
			var a struct{ Customer string }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			return fmt.Sprintf(`{"customer":%q,"status":"active"}`, a.Customer), nil
		},
		"get_stock": func(_ context.Context, _ json.RawMessage) (string, error) {
			return `{"sku":"SKU-1","available":40}`, nil
		},
		"create_order": func(_ context.Context, args json.RawMessage) (string, error) {
			time.Sleep(5 * time.Millisecond) // a real write takes time; makes races visible
			s.mu.Lock()
			defer s.mu.Unlock()
			id := fmt.Sprintf("ORD-%04d", len(s.orders)+1)
			s.orders = append(s.orders, id)
			return fmt.Sprintf(`{"order_id":%q}`, id), nil
		},
	}
}

var toolDecl = []string{"get_customer", "get_stock", "create_order"}

func main() {
	baseURL := flag.String("base-url", "http://127.0.0.1:8090/v1", "OpenAI-compatible base URL")
	model := flag.String("model", "deepseek-flash", "model or alias")
	policyPath := flag.String("policy", "examples/policy.json", "tool policy JSON")
	naive := flag.Bool("naive", false, "run every tool call concurrently, without the executor")
	flag.Parse()

	var tools []chat.Tool
	for _, n := range toolDecl {
		tools = append(tools, chat.Tool{Type: "function", Function: json.RawMessage(fmt.Sprintf(`{"name":%q,"parameters":{"type":"object"}}`, n))})
	}
	client := &chat.Client{BaseURL: *baseURL, APIKey: os.Getenv("FVM_API_KEY")}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	resp, err := client.Complete(ctx, chat.Request{Model: *model, Tools: tools,
		Messages: []chat.Message{{Role: "user", Content: "order for ACME-DEMO two units of SKU-1"}}})
	if err != nil {
		log.Fatal(err)
	}
	if len(resp.Choices) == 0 {
		log.Fatal("no choices")
	}
	calls := resp.Choices[0].Message.ToolCalls

	st := &store{}
	h := st.handlers()
	summary := map[string]any{"served_model": resp.Model, "tool_calls": len(calls)}
	if *naive {
		var wg sync.WaitGroup
		for _, c := range calls {
			wg.Add(1)
			go func(c chat.ToolCall) {
				defer wg.Done()
				_, _ = h[c.Function.Name](ctx, json.RawMessage(c.Function.Arguments))
			}(c)
		}
		wg.Wait()
		summary["mode"] = "naive"
	} else {
		pol, err := executor.LoadPolicy(*policyPath)
		if err != nil {
			log.Fatal(err)
		}
		ex := &executor.Executor{Policy: pol, Handlers: h, Ledger: executor.NewMemoryLedger()}
		if err := ex.Check(); err != nil {
			log.Fatal(err)
		}
		summary["mode"] = "executor"
		summary["outcomes"] = ex.Run(ctx, calls)
	}
	st.mu.Lock()
	summary["orders_created"] = len(st.orders)
	summary["orders"] = st.orders
	st.mu.Unlock()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(summary)
}
