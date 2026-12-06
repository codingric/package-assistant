# ADR 0001: Classifier model for `llm-classifier-text`

- **Status:** accepted
- **Date:** 2026-12-06
- **Deciders:** package-assistant maintainer

## Context

`package-assistant` classifies inbound package emails with a local llama.cpp
server (`llm-classifier-text` on node3, 4 cores) and returns one of
`delivered`, `order_received` or `not_delivered` to Home Assistant. Two
constraints shape the choice of model:

- Home Assistant's `rest_command` defaults to a **10s timeout**, and
  `package_assistant` sets no override. The classifier must stay well under it,
  warm, on 4 CPU threads.
- A wrong `delivered` fires a bogus package notification, so the classifier's
  delivery recall matters, and false positives are the worst failure. A
  downgrade-only guard (`verifyClassification`) already protects against
  unsupported verdicts, but it can never upgrade a missed delivery.

The previous backend was Qwen2.5-1.5B-Instruct Q4_K_M (5-8s warm, ~13s cold).
Earlier candidates were already rejected: Qwen2.5-4B (16-20s, timed out),
Qwen3-1.7B (thinking mode, missed deliveries), Llama-3.2-3B (10-14s, invented
order numbers), Qwen3-VL-2B (less accurate).

## Decision

Serve **LFM2-1.2B-Instruct Q4_K_M** (`LiquidAI/LFM2-1.2B-GGUF`) as the
classifier on `llm-classifier-text`, and send its model path as `LLM_MODEL`
to `package-assistant`.

## Considered options

Evaluated head-to-head on the same 73 real emails (9 senders), same prompt,
JSON schema and guard, same llama.cpp server settings (4 threads,
`--parallel 1`, 16k ctx), warmup excluded, on the same 4-core node.

| Model | Accuracy | `delivered` recall | Median | p95 | Max |
|---|---|---|---|---|---|
| **LFM2-1.2B** | **68/73 (93.2%)** | **15/18** | **4.65s** | 7.1s | 12.7s |
| LFM2.5-1.2B | 68/73 (93.2%) | 15/18 | 4.65s | 7.7s | 12.4s |
| Qwen2.5-1.5B (previous) | 68/73 (93.2%) | 15/18 | 6.38s | 9.5s | 10.4s |
| Gemma-3-1B | 61/73 (83.6%) | 10/18 | 7.42s | 11.7s | 19.4s |
| Llama-3.2-1B | 54/73 (74.0%) | 0/18 | 4.75s | 6.6s | 12.7s |
| Qwen2.5-0.5B | 50/73 (68.5%) | 0/18 | 4.08s | 9.7s | 107s |

Also run: the 4 package-assistant fixtures, 3 rounds each, with a unique nonce
per request to defeat KV caching. LFM2-1.2B, LFM2.5-1.2B and Qwen2.5-1.5B all
scored 12/12 with correctly grounded order numbers; `shipped.json` stayed
`not_delivered` every time.

Notes on the rejects:

- **Qwen2.5-0.5B, Llama-3.2-1B**: never predicted `delivered` for any delivery
  email. The one class that triggers a notification is effectively at 0%.
- **Gemma-3-1B**: less accurate and slower than the incumbent.
- **LFM2.5-1.2B**: a statistical tie with LFM2-1.2B (identical accuracy and
  delivery recall, identical median; predictions differ on 2/73 emails, one
  each way). No measurable gain, so switching would churn production for
  nothing.

LFM2-1.2B vs the previous Qwen2.5-1.5B was paired: 67 emails both correct, 1
LFM2-only, 1 Qwen-only, 71/73 identical predictions, no false `delivered` for
either. LFM2 was reproduced twice with identical per-class recall.

## Consequences

- ~27% lower median latency (4.6s vs 6.4s) gives real margin under the 10s
  Home Assistant timeout, which the previous model only just met on cold or
  busy nodes.
- Same accuracy and delivery recall on the sample; the guard remains the
  safety net against unsupported `delivered` verdicts.
- Model is ~0.7GB instead of ~1.1GB, so init-container download is smaller.
- Rollback is one manifest change: `~/src/k3s` `llm-classifier-text.yaml`
  (init URL + `--model`) and `LLM_MODEL` in `package-assistant.yaml`.
- The sample is 73 emails from 9 senders: the tie is solid (71/73 identical
  predictions) but not a guarantee on rarer email shapes. Re-run the harness
  when the corpus grows.
- Evaluation artifacts store labels and timings only; no mail content, no PII
  enters this repo. The corpus lives outside it.
