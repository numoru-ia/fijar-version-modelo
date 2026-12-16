// Package mock is a small OpenAI-compatible chat-completions server for tests and
// demos. The models it serves are fictitious: it imitates no real model's behaviour.
//
// What it can do:
//   - serve an alias (for example "deepseek-flash") with a model you choose, and switch
//     that model at runtime (POST /admin/alias), the way a provider moves an alias;
//   - make some models worse at a task ("regressed" models), so an eval gate has
//     something to catch;
//   - answer a request that declares tools with several tool calls in one turn,
//     including the same write twice, so an executor has something to deduplicate.
package mock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/numoru-ia/fijar-version-modelo/internal/chat"
)

// Server is the mock.
type Server struct {
	mu        sync.Mutex
	aliases   map[string]string
	regressed map[string]bool
	seq       atomic.Int64
}

// New returns a server with the given alias -> model map and the set of regressed models.
func New(aliases map[string]string, regressed []string) *Server {
	s := &Server{aliases: map[string]string{}, regressed: map[string]bool{}}
	for a, m := range aliases {
		s.aliases[a] = m
	}
	for _, m := range regressed {
		s.regressed[m] = true
	}
	return s
}

// SetAlias points an alias at a model.
func (s *Server) SetAlias(alias, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aliases[alias] = model
}

func (s *Server) resolve(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.aliases[name]; ok {
		return m, true
	}
	for _, m := range s.aliases { // a concrete model name is served as itself
		if m == name {
			return m, true
		}
	}
	return "", false
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.complete)
	mux.HandleFunc("POST /admin/alias", s.setAlias)
	mux.HandleFunc("GET /admin/aliases", s.listAliases)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	return mux
}

func (s *Server) setAlias(w http.ResponseWriter, r *http.Request) {
	var body struct{ Alias, Model string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Alias == "" || body.Model == "" {
		http.Error(w, `{"error":{"message":"need alias and model"}}`, http.StatusBadRequest)
		return
	}
	s.SetAlias(body.Alias, body.Model)
	writeJSON(w, http.StatusOK, map[string]string{"alias": body.Alias, "model": body.Model})
}

func (s *Server) listAliases(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	out := make(map[string]string, len(s.aliases))
	for a, m := range s.aliases {
		out[a] = m
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	var req chat.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("invalid JSON body"))
		return
	}
	model, ok := s.resolve(req.Model)
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError(fmt.Sprintf("model %q not found", req.Model)))
		return
	}
	if len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, apiError("messages is empty"))
		return
	}
	last := req.Messages[len(req.Messages)-1]
	msg := chat.Message{Role: "assistant"}
	finish := "stop"
	switch {
	case len(req.Tools) > 0 && last.Role == "user":
		msg.ToolCalls = s.toolCalls(last.Content)
		finish = "tool_calls"
	case last.Role == "tool":
		msg.Content = "Done."
	default:
		msg.Content = s.answer(model, last.Content)
	}
	n := s.seq.Add(1)
	resp := chat.Response{
		ID:                fmt.Sprintf("mock-%d", n),
		Model:             model,
		SystemFingerprint: fingerprint(model),
		Choices:           []chat.Choice{{Index: 0, Message: msg, FinishReason: finish}},
		Usage:             usage(req, msg),
	}
	writeJSON(w, http.StatusOK, resp)
}

// answer handles "extract: <value>" prompts: a good model returns the JSON the case
// expects; a regressed model wraps it in prose, which breaks a strict parser.
func (s *Server) answer(model, prompt string) string {
	v, ok := strings.CutPrefix(strings.TrimSpace(prompt), "extract:")
	if !ok {
		return "ok"
	}
	v = strings.TrimSpace(v)
	if s.regressed[model] {
		return "Sure! The value you asked for is " + v + "."
	}
	b, _ := json.Marshal(map[string]string{"value": v})
	return string(b)
}

// toolCalls emits, in one turn: a read of the customer, a read of the stock, and the
// same order written twice (different call ids, JSON fields in a different order).
func (s *Server) toolCalls(prompt string) []chat.ToolCall {
	customer := "ACME-DEMO"
	if c, ok := strings.CutPrefix(strings.TrimSpace(prompt), "order for "); ok {
		customer = strings.Fields(c)[0]
	}
	n := s.seq.Add(1)
	id := func(i int) string { return fmt.Sprintf("call_%d_%d", n, i) }
	return []chat.ToolCall{
		{ID: id(1), Type: "function", Function: chat.FunctionCall{Name: "get_customer", Arguments: fmt.Sprintf(`{"customer":%q}`, customer)}},
		{ID: id(2), Type: "function", Function: chat.FunctionCall{Name: "get_stock", Arguments: `{"sku":"SKU-1"}`}},
		{ID: id(3), Type: "function", Function: chat.FunctionCall{Name: "create_order", Arguments: fmt.Sprintf(`{"customer":%q,"sku":"SKU-1","qty":2}`, customer)}},
		{ID: id(4), Type: "function", Function: chat.FunctionCall{Name: "create_order", Arguments: fmt.Sprintf(`{"qty":2,"sku":"SKU-1","customer":%q}`, customer)}},
	}
}

func usage(req chat.Request, msg chat.Message) chat.Usage {
	in := 0
	for _, m := range req.Messages {
		in += len(strings.Fields(m.Content)) + 4
	}
	out := len(strings.Fields(msg.Content)) + 10*len(msg.ToolCalls) + 1
	return chat.Usage{PromptTokens: in, CompletionTokens: out, TotalTokens: in + out}
}

func fingerprint(model string) string {
	sum := sha256.Sum256([]byte(model))
	return "fp_" + hex.EncodeToString(sum[:5])
}

func apiError(msg string) map[string]any {
	return map[string]any{"error": map[string]string{"message": msg, "type": "invalid_request_error"}}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ParseAliases parses "alias=model,alias2=model2".
func ParseAliases(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		a, m, ok := strings.Cut(part, "=")
		if !ok || a == "" || m == "" {
			return nil, fmt.Errorf("bad alias %q, want alias=model", part)
		}
		out[a] = m
	}
	return out, nil
}

// Sorted returns the keys of a map in order (for stable output).
func Sorted(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
