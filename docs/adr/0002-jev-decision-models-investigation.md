# ADR 0002: Investigate JEV decision models as the email classifier

- **Status:** investigation updated 2026-12-07; LFM2-1.2B stays in production
- **Date:** 2026-12-07
- **Pairs with:** ADR 0001 (LFM2-1.2B selected for `llm-classifier-text`)

## Context

JEV-style models ("Jev", "jevos") are decision models, not chat models: you
send a text plus typed questions and get back probabilities for each answer.
That matches package-assistant's `classification` field better than text
generation. The question: is there a JEV model that fits this infrastructure
and beats LFM2-1.2B (ADR 0001)?

## How JEV is actually used (from the official docs)

The API is `POST /v1/systemone` on the `jev` binary, with the OpenVINO model
folder:

```json
{"model": "jev-latest", "state": "<email text>",
 "questions": {
   "class": {"type": "choice", "instructions": "Which class is this email?",
             "criteria": {"delivered": "...", "order_received": "...", "not_delivered": "..."}},
   "delivered": {"type": "noul", "instructions": "Has it already been delivered?"}}}
```

Question types are `noul` (P(yes)), `choice` (criterion map) and `score`
(ordered levels); one request can ask several questions about the same text,
which is read once. There is no chat prompt and no generation - my first probe
failed because I sent a chat-completions prompt, which the model cannot answer
that way.

## Constraints (from the deployment)

- All cluster nodes are **arm64 Linux**. The JEV release ships only
  `jev-linux-x64`, `jev-macos-arm64` and `jev-windows-x64`: **no Linux arm64
  binary**, so production use would need a source build (OpenVINO SDK, CMake,
  Ninja) or a different runtime.
- llama.cpp server on a 4-core CPU node, 8Gi limit, no GPU.
- Home Assistant `rest_command` 10s timeout.
- The service returns `provider` and `order_number` too. A decision model
  cannot extract them; the existing regex/domain grounding would have to carry
  them.
- Public repo: no mail content or PII in evaluation artifacts.

## Findings

| Candidate | Size / licence | Fits hardware? | Fits serving stack? |
|---|---|---|---|
| `feder-cr/jev` (jevos-v5) | OpenVINO INT8 ~0.6GB, GGUF 619MB; MIT | Yes, CPU-only (~1GB RAM) | **Only via the `jev` binary.** GGUF in stock llama.cpp is a text shell |
| `chaoliangUNSW/Jev-Style-2B-Decision-v4` | Q4_K_M 1.27GB; Apache-2.0 | Yes | No: needs bundled `jev-score-v2` scorer, not stock llama.cpp |
| `autotrust/JEV-27B` | Q4_K_M 16.5GB; gated | No: GPU-class, exceeds 8Gi | No |
| OpenJev (27B) | CC BY-NC 4.0 | No | No, and the licence rules out production |

GGUF smoke test (`jevos-v4-q4_k_m.gguf` in the bench llama.cpp): the server
loads it, but every request - yes/no, the production prompt, even "say hello" -
returns empty content and repeated `<function1<function...` tokens until
`max_tokens`. The decision head lives in the JEV runtime, not the GGUF.

Evaluation of `jevos-v5` with the documented API, 73 real emails, same body
cleaning and the same classification guard as the LLM runs (on a Mac arm64,
10 threads - the only place the official binary runs; the cluster is arm64
Linux and has no binary):

| Configuration | Accuracy | delivered | order_received | not_delivered | False delivered | Median |
|---|---|---|---|---|---|---|
| jev `choice` + guard | 66/73 (90.4%) | 15/18 | 10/14 | 41/41 | 0 | 1.05s |
| jev `choice` + `order_received` noul rescue (≥0.5) | **68/73 (93.2%)** | 15/18 | 12/14 | 41/41 | 0 | 1.10s |
| LFM2-1.2B (ADR 0001, prod) | 68/73 (93.2%) | 15/18 | 14/14 | 39/41 | 0 | 4.65s |

The plain `choice` is weaker than LFM2, mainly on order confirmations
(10/14). Rescuing `not_delivered` with a high `order_received` noul ties LFM2
exactly with zero false deliveries - but that rescue is an *upgrade* rule,
the opposite of the production guard's downgrade-only policy, so it would be
a deliberate design change. Latency is ~4x better (1.1s vs 4.6s median, p95
1.5s vs 7.1s). Context is 8192 tokens; the longest fixtures took 11.5s on the
Mac, over the HA timeout, so long emails remain a concern.

## Decision

Do **not** switch the classifier to a JEV model now. Keep LFM2-1.2B (ADR
0001). JEV is promising on speed and clean on false deliveries, but:

1. it needs an arm64 Linux build before it can even be deployed,
2. it does not beat LFM2 on accuracy without an upgrade rule that changes the
   guard's safety model,
3. it cannot produce `provider`/`order_number`.

Revisit if the arm64 build exists and a 73-email run beats 68/73 with
downgrade-only guard semantics, delivered recall ≥ 15/18, zero false
delivered, and p95 under 8s on the cluster.

## Consequences

- No production change; classifier stays LFM2-1.2B.
- If pursued: build `jev` for Linux arm64, containerise, add a `/v1/systemone`
  adapter to `package-assistant` (or a sidecar), and rerun the harness in
  cluster.
- The upside is real: a 0.6GB decision model at ~1s would remove all timeout
  pressure; the cost is a new runtime and a hybrid pipeline.
- Evaluation artifacts store labels, probabilities and timings only; no mail
  content, no PII.
