# ADR 0002: Investigate JEV decision models as the email classifier

- **Status:** proposed (investigation)
- **Date:** 2026-12-07
- **Pairs with:** ADR 0001 (LFM2-1.2B selected for `llm-classifier-text`)

## Context

JEV-style models ("Jev", "jevos", "OpenJev") are decision models rather than
chat models: instead of generating text, they answer typed decisions (yes/no,
choice among slots) in one pass. On paper that matches the `classification`
field of package-assistant's output (`delivered`, `order_received`,
`not_delivered`) better than a generative LLM, and small JEV models are built
for CPUs.

The question: is there a JEV model that (a) fits this infrastructure and
(b) classifies package emails better than LFM2-1.2B (ADR 0001)?

## Constraints (from the deployment)

- llama.cpp server on a 4-core CPU node, 4 threads, 16k context, GGUF,
  no GPU. ~8Gi memory limit.
- Home Assistant `rest_command` 10s timeout; warm latency must stay well under.
- The service speaks OpenAI-compatible `/v1/chat/completions`; a new runtime
  must either speak that or be wrapped.
- Output is not just the class: `provider` and `order_number` are extracted
  from the email, and `order_number` is grounded against the email text
  (`verifyOrderNumber`). A decision-only model cannot produce those fields.
- Public repo: no mail content or PII in evaluation artifacts.

## Findings so far (desk research + smoke test, 2026-12-07)

| Candidate | Size / licence | Fits hardware? | Fits serving stack? |
|---|---|---|---|
| `feder-cr/jev` (jevos-v4) | Q4_K_M 619MB, Q8 943MB; MIT | Yes (runs in ~1GB, CPU) | **No, not as-is.** Loads in stock llama.cpp but generates garbage |
| `chaoliangUNSW/Jev-Style-2B-Decision-v4` | Q4_K_M 1.27GB; Apache-2.0 | Yes | No: needs bundled `jev-score-v2` scorer and block attention, not stock llama.cpp |
| `autotrust/JEV-27B` | Q4_K_M 16.5GB; gated | No: GPU/vLLM-class hardware, exceeds the 8Gi limit | No |
| OpenJev (27B) | CC BY-NC 4.0 | No | No, and the licence rules out production use |

Smoke test of `jevos-v4-q4_k_m.gguf` in llama.cpp (same server settings as the
bench in ADR 0001): the server loads the model, but every request - a yes/no
question, the production classify prompt, even "say hello" - returns empty
`content` and repeated `<function1<function...` tokens until `max_tokens`.
Reported capabilities are `['completion']` only. Conclusion: the GGUF is a
text-model shell; the decision behaviour lives in the JEV runtime (OpenVINO
`model/` folder for `jev`, `jev-score-v2` for the 2B), not in the GGUF. This
matches published warnings about "hollow" JEV GGUFs.

## Decision

Do **not** switch the classifier to a JEV model now. Keep LFM2-1.2B
(ADR 0001) and treat JEV as an open investigation with the acceptance
criteria below. Only the `feder-cr/jev` runtime is worth a time-boxed spike;
the rest are ruled out by hardware or licence.

## Acceptance criteria for a JEV spike

A JEV candidate replaces LFM2 only if all of these hold, measured with the
same harness (73 real emails, 9 senders, fixtures ×3 rounds with nonces):

1. `delivered` recall ≥ 15/18 and **zero** false `delivered` on non-delivery
   emails (the guard may stay, but must not be relied on to rescue the model).
2. Overall accuracy ≥ 68/73, marketably above the LFM2 tie, not just equal.
3. Median latency ≤ 4.6s and p95 ≤ 8s on 4 threads.
4. `provider` and `order_number` can still be produced to the current
   standard, with the model's help or by the existing regex/domain grounding.
5. Serves the OpenAI chat-completions shape, or a thin adapter keeps
   `package-assistant` unchanged.
6. Runs in the existing node3 deployment (CPU only, <8Gi), no new GPU node.

## Spike plan (if pursued)

1. Build a container from the `jev` runtime (MIT, OpenVINO, CPU) and verify it
   answers multi-class decisions and can be driven per email.
2. Adapt `scripts/classify_mail.py` to the jev interface; keep the guard and
   the order-number grounding as the comparison baseline.
3. Run the 73-email harness and the fixtures against jevos-v4, alongside the
   LFM2 numbers from ADR 0001 on the same host.
4. Record the result here and either accept a switch or close the
   investigation.

## Consequences

- No production change now; the classifier stays LFM2-1.2B.
- The interesting upside remains open: a decision model is structurally a
  better fit for a 3-class label than generation, and a 0.6GB CPU model would
  be faster and lighter if the runtime proved usable.
- The main risk is architectural: JEV returns decisions, not text, so the
  extraction fields (`provider`, `order_number`) would still need a text model
  or the existing heuristic grounding. A hybrid (JEV for the class, regex for
  the rest) is the realistic shape.
