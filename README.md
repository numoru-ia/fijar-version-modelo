# fijar-version-modelo

**When the model changes and your API call doesn't.** A small Go reference (standard
library only) for three controls a team running AI agents in production needs when a
provider can move the model behind a name:

1. **Record the model that actually answered**, not only the alias you asked for, and
   flag the moment it changes (`internal/trace`, `cmd/drift-check`).
2. **Gate the change with your own evals**: same cases on the old and the new model,
   block if quality drops or a must-pass case fails (`internal/gate`, `cmd/eval-gate`).
3. **Make parallel tool calls safe**: reads run concurrently, writes run one at a time in
   order, and each write carries an idempotency key so the same order or e-mail is never
   executed twice (`internal/executor`).

It comes with a fictitious OpenAI-compatible server (`cmd/mock-llm`) so everything runs
locally with no API key.

Companion article (Spanish, English, Portuguese):
<https://numoru.com/en/contributions/fijar-version-modelo-deepseek>

## Why

On 2026-12-14 DeepSeek released DeepSeek-V4.1-Flash-1214. Its release note says API calls
remain unchanged, and its models and pricing page says the model name `deepseek-flash` is
now served by DeepSeek-V4.1-Flash-1214, while the legacy names `deepseek-v4-flash` and
`deepseek-v4-flash-vision-exp` are still accepted but their models were retired and their
requests are served by 1214. The pricing page lists no dated model name you could pin.
The release note also describes parallel tool calls.

- Release note: <https://api-docs.deepseek.com/news/news261214/>
- Models and pricing: <https://api-docs.deepseek.com/quick_start/pricing>

So an agent that called any of those names changed model without a deploy on its side.
The same happens with any provider that serves moving aliases. This repository does not
test DeepSeek or any other real model: it shows the controls, against a mock.

## Quick start

```bash
go build -o bin/ ./cmd/...
./examples/demo.sh        # needs curl and jq
```

The demo:

1. serves the alias `deepseek-flash` with the fictitious `demo-flash-a` and runs
   `examples/cases.jsonl` (baseline);
2. moves the alias to `demo-flash-b`, which answers extraction prompts in prose;
3. runs the same cases: `drift-check` reports the change and `eval-gate` blocks
   (exit 1) because a must-pass case fails and the pass rate drops;
4. asks for one turn with tools; the mock returns four parallel calls including the
   same `create_order` twice. A naive concurrent runner creates 2 orders; the executor
   creates 1 and reports the second as deduplicated.

## Use it with your provider

Any OpenAI-compatible chat-completions endpoint works. Put the key in the environment,
never in a file under version control:

```bash
export FVM_API_KEY=...            # read by eval-run and tool-demo; never written to traces
bin/eval-run -base-url https://your-provider/v1 -model your-alias \
  -cases your-cases.jsonl -trace trace.jsonl -out candidate.jsonl
bin/drift-check -trace trace.jsonl -expect your-alias=the-model-you-validated
bin/eval-gate -baseline baseline.jsonl -candidate candidate.jsonl -max-drop 2
```

- **Cases** (`examples/cases.jsonl`): `id`, `prompt`, `expect` (exact expected answer)
  and optional `must_pass`. Exact match keeps the demo simple; in real use, swap the
  check in `cmd/eval-run` for your own scorer.
- **Trace** (JSONL, one line per call): time, case id, requested `alias`, `served_model`
  (the response's `model` field), `fingerprint` (`system_fingerprint`, when the provider
  sends one), latency, tokens, number of tool calls, and `drift` when the served model
  changed. The trace is appended across runs, so drift is detected across days.
- **Gate**: both runs must contain exactly the same case ids. Options:
  `-max-drop` (pass-rate points), `-max-latency-increase`, `-max-token-increase`
  (relative). Exit 0 pass, 1 block, 2 input error, so it can be a CI step.

What the served `model` field can and cannot tell you depends on the provider: if the
provider returns the alias instead of the concrete version, the trace can only show
that, and the eval gate is your remaining signal. Run it on a schedule, not only on
deploys.

## The executor

```go
pol, _ := executor.LoadPolicy("policy.json")
ex := &executor.Executor{Policy: pol, Handlers: handlers, Ledger: executor.NewMemoryLedger()}
if err := ex.Check(); err != nil { ... }      // every tool needs a policy and a handler
outcomes := ex.Run(ctx, resp.Choices[0].Message.ToolCalls)
messages := executor.Messages(outcomes)      // tool messages for the next request
```

Policy (`examples/policy.json`):

```json
{ "tools": {
  "get_customer": { "kind": "read" },
  "create_order": { "kind": "write", "key_fields": ["customer", "sku", "qty"] } } }
```

- Tools not in the policy are rejected, not executed.
- Reads run concurrently. Writes run after the reads, one at a time, in the order the
  model listed them. A model that emits calls in the same turn is declaring them
  independent; if your writes depend on each other, make the model call them in
  separate turns.
- The idempotency key is the `idempotency_key` argument if the model sends one;
  otherwise it is derived from the tool name and the `key_fields` (all arguments if none),
  independent of call id and JSON field order.
- A write whose key was already executed returns the first result and is not run again.
  A failed write is not recorded, so a retry runs it. `MemoryLedger` forgets on restart:
  in production implement `Ledger` on durable storage (a table with a unique key), and
  pass the same key to the downstream API if it supports idempotency keys.

## Layout

```
cmd/mock-llm      fictitious OpenAI-compatible server (alias switching, parallel tool calls)
cmd/eval-run      runs cases, writes trace + results
cmd/eval-gate     baseline vs candidate decision for CI
cmd/drift-check   which model served each alias, and when it changed
cmd/tool-demo     one turn with parallel tool calls: naive vs executor
internal/chat     minimal OpenAI-compatible client
internal/trace    recorder and drift detection
internal/gate     comparison and thresholds
internal/executor read/write policy, ordering and idempotency
internal/mock     the mock server
```

## Limits

- The mock's models and their behaviour are invented to exercise the controls. Nothing
  here measures DeepSeek or any real model.
- Pinning a version is only possible if your provider offers a dated name or you serve
  the weights yourself; this repository records and gates, it cannot pin.
- Exact-match scoring is a placeholder for your own evaluation.

## License

Apache 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Not affiliated with DeepSeek.
