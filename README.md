# package-assistant

Receives CloudMailIn email webhooks and uses a local LLM (llama.cpp server,
OpenAI-compatible chat completions API) to classify the email as one of:

| Classification  | Meaning                                                                                                                    |
| --------------- | -------------------------------------------------------------------------------------------------------------------------- |
| `delivered`     | The email confirms a package was **actually delivered** — completed, past tense. Forwarded delivery notices count.          |
| `order_received`| The email confirms a new order was placed ("Thanks for your order", `Ordered: ...`), even if a progress tracker lists "Delivered" as a step. |
| `not_delivered` | Everything else: marketing, newsletters, dispatch/customs notices, out-for-delivery, expected dates, failed attempts, ambiguous mail. |

For every email it also extracts the merchant/carrier `provider` and the
merchant `order_number`. Order numbers are grounded: the model's value is only
accepted when it appears verbatim in the email; otherwise the number is read
deterministically from the email (Amazon `250-1234567-1234567` ids or text
following "Order #"/"order number"). Ambiguous emails return `""` instead of a
guess. A model that changes one digit cannot corrupt the result.

Classifications are grounded the same way. A `delivered` verdict must be backed
by completed-delivery wording ("was delivered", "delivered today", "was left
near the front door"); a `order_received` verdict must be backed by
order-placement wording ("Thanks for your order"). A verdict the email does not
support is downgraded to `not_delivered` — never upgraded. This is what keeps a
package that is merely **shipped and in transit** out of the delivery
notification: such emails say "Your package was shipped!" and "Arriving
tomorrow", and their progress tracker lists "Delivered" only as a step still to
come.

The service responds only after inference completes, so callers must tolerate
the latency (tens of seconds per email on a small CPU-hosted model).

## Endpoints

| Path        | Method | Description                                                                                                  |
| ----------- | ------ | ------------------------------------------------------------------------------------------------------------ |
| `/parse`    | POST   | CloudMailIn webhook. `200` with the JSON verdict **only for `delivered`**; `400` for the other classes; `502` if the LLM cannot be reached or its answer cannot be parsed. Preserves the Home Assistant delivery-notification trigger. |
| `/classify` | POST   | CloudMailIn webhook. `200` with the JSON verdict for **every** class; `502` on LLM failure.                   |
| `/health`   | GET    | `200 {"status":"ok"}` when the LLM API is reachable, `503` otherwise.                                        |

Both webhook endpoints accept either the raw CloudMailIn JSON or an object
wrapping it as `{"payload": ...}`.

Successful response:

```json
{"classification":"delivered","provider":"Amazon","order_number":"250-1111111-1111111"}
```

`/health` queries the LLM server's `/v1/models` (no inference) and is suitable
as a Kubernetes readiness probe. Point the CloudMailIn webhook URL at `/parse`
or `/classify`.

## Configuration

| Env var       | Default                                                        | Description                              |
| ------------- | -------------------------------------------------------------- | ---------------------------------------- |
| `LLM_API_URL` | `http://llm-classifier-text:8080/v1/chat/completions`           | Chat completions endpoint                |
| `LLM_MODEL`   | `/models/Qwen2.5-1.5B-Instruct-Q4_K_M.gguf`                     | Model name sent in the request           |
| `LLM_API_KEY` | *(empty)*                                                       | Bearer token, if the server requires one |
| `PORT`        | `8080`                                                          | HTTP listen port                         |

The server listens on port `8080`.
