// Package executor runs the tool calls of one model turn safely when the model asks
// for several of them at once (parallel tool calls).
//
// Reads run concurrently. Writes run one at a time, in the order the model listed
// them, and each write carries an idempotency key: a write whose key was already
// executed is not executed again, its first result is returned instead.
package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
)

// Kind classifies a tool.
type Kind string

const (
	Read  Kind = "read"
	Write Kind = "write"
)

// ToolPolicy describes one tool.
type ToolPolicy struct {
	Kind Kind `json:"kind"`
	// KeyFields are the argument fields that identify the business operation
	// (for example customer, sku and qty for an order). Two calls with the same
	// values are the same operation. Empty means: all arguments.
	KeyFields []string `json:"key_fields,omitempty"`
}

// Policy maps tool names to their policy. Tools not listed are rejected.
type Policy struct {
	Tools map[string]ToolPolicy `json:"tools"`
}

// LoadPolicy reads and validates a JSON policy file.
func LoadPolicy(path string) (Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, err
	}
	return ParsePolicy(b)
}

// ParsePolicy validates a JSON policy.
func ParsePolicy(b []byte) (Policy, error) {
	var p Policy
	if err := json.Unmarshal(b, &p); err != nil {
		return Policy{}, fmt.Errorf("policy: %w", err)
	}
	if len(p.Tools) == 0 {
		return Policy{}, fmt.Errorf("policy: no tools")
	}
	for name, t := range p.Tools {
		switch t.Kind {
		case Read:
			if len(t.KeyFields) > 0 {
				return Policy{}, fmt.Errorf("policy: %s: key_fields only apply to writes", name)
			}
		case Write:
		default:
			return Policy{}, fmt.Errorf("policy: %s: kind must be read or write, got %q", name, t.Kind)
		}
	}
	return p, nil
}

// Handler executes one tool with its JSON arguments.
type Handler func(ctx context.Context, args json.RawMessage) (string, error)

// Ledger remembers executed writes by idempotency key. Use a durable implementation
// in production so a retry after a crash is also deduplicated.
type Ledger interface {
	Get(key string) (result string, ok bool)
	Put(key, result string)
}

// MemoryLedger is an in-memory Ledger.
type MemoryLedger struct {
	mu sync.Mutex
	m  map[string]string
}

// NewMemoryLedger returns an empty ledger.
func NewMemoryLedger() *MemoryLedger { return &MemoryLedger{m: map[string]string{}} }

// Get implements Ledger.
func (l *MemoryLedger) Get(key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.m[key]
	return r, ok
}

// Put implements Ledger.
func (l *MemoryLedger) Put(key, result string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m[key] = result
}

// Outcome is what happened to one tool call.
type Outcome struct {
	CallID       string `json:"call_id"`
	Tool         string `json:"tool"`
	Kind         Kind   `json:"kind,omitempty"`
	Key          string `json:"idempotency_key,omitempty"`
	Executed     bool   `json:"executed"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
	Result       string `json:"result,omitempty"`
	Error        string `json:"error,omitempty"`
}

// Executor runs tool calls under a policy.
type Executor struct {
	Policy   Policy
	Handlers map[string]Handler
	Ledger   Ledger
}

// Check reports policy entries without handler and handlers without policy.
func (e *Executor) Check() error {
	for name := range e.Policy.Tools {
		if e.Handlers[name] == nil {
			return fmt.Errorf("executor: tool %q has a policy but no handler", name)
		}
	}
	for name := range e.Handlers {
		if _, ok := e.Policy.Tools[name]; !ok {
			return fmt.Errorf("executor: handler %q has no policy entry", name)
		}
	}
	return nil
}

// Run executes the tool calls of one turn and returns one outcome per call, in the
// order of calls. Reads run first and concurrently; then writes run one by one in the
// order the model listed them. A model that emits calls in parallel is saying they are
// independent of each other, so reads never need to see this turn's writes.
func (e *Executor) Run(ctx context.Context, calls []chat.ToolCall) []Outcome {
	out := make([]Outcome, len(calls))
	var wg sync.WaitGroup
	var writes []int
	for i, c := range calls {
		out[i] = Outcome{CallID: c.ID, Tool: c.Function.Name}
		tp, ok := e.Policy.Tools[c.Function.Name]
		if !ok {
			out[i].Error = "tool not allowed by policy"
			continue
		}
		out[i].Kind = tp.Kind
		if tp.Kind == Write {
			writes = append(writes, i)
			continue
		}
		wg.Add(1)
		go func(i int, c chat.ToolCall) {
			defer wg.Done()
			res, err := e.Handlers[c.Function.Name](ctx, json.RawMessage(c.Function.Arguments))
			out[i].Executed = true
			if err != nil {
				out[i].Error = err.Error()
				return
			}
			out[i].Result = res
		}(i, c)
	}
	wg.Wait()

	for _, i := range writes {
		c := calls[i]
		key, err := IdempotencyKey(c.Function.Name, e.Policy.Tools[c.Function.Name], c.Function.Arguments)
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		out[i].Key = key
		if prev, ok := e.Ledger.Get(key); ok {
			out[i].Deduplicated = true
			out[i].Result = prev
			continue
		}
		if err := ctx.Err(); err != nil {
			out[i].Error = err.Error()
			continue
		}
		res, err := e.Handlers[c.Function.Name](ctx, json.RawMessage(c.Function.Arguments))
		out[i].Executed = true
		if err != nil {
			// A failed write is not recorded: a retry may run it again.
			out[i].Error = err.Error()
			continue
		}
		e.Ledger.Put(key, res)
		out[i].Result = res
	}
	return out
}

// Messages converts outcomes into tool messages to send back to the model.
func Messages(outs []Outcome) []chat.Message {
	msgs := make([]chat.Message, 0, len(outs))
	for _, o := range outs {
		content := o.Result
		if o.Error != "" {
			content = `{"error":` + quote(o.Error) + `}`
		}
		msgs = append(msgs, chat.Message{Role: "tool", ToolCallID: o.CallID, Content: content})
	}
	return msgs
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// IdempotencyKey returns the key for a write. An explicit string argument
// "idempotency_key" wins; otherwise the key is derived from the tool name and the
// policy's key fields (all arguments if none), so the same business operation always
// gets the same key whatever the call id or the order of JSON fields.
func IdempotencyKey(tool string, tp ToolPolicy, rawArgs string) (string, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "", fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	if k, ok := args["idempotency_key"].(string); ok && k != "" {
		return tool + ":" + k, nil
	}
	picked := args
	if len(tp.KeyFields) > 0 {
		picked = map[string]any{}
		fields := append([]string(nil), tp.KeyFields...)
		sort.Strings(fields)
		for _, f := range fields {
			v, ok := args[f]
			if !ok {
				return "", fmt.Errorf("missing key field %q", f)
			}
			picked[f] = v
		}
	}
	b, err := json.Marshal(picked) // map keys are marshalled in sorted order
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(tool+"\x00"), b...))
	return tool + ":" + hex.EncodeToString(sum[:12]), nil
}
