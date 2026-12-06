# AGENTS.md

Guidance for coding agents working on **package-assistant**. Keep this file
current when you change behaviour, defaults, or the cluster setup.

## PII policy — this repo is public

`github.com/codingric/package-assistant` is **public**. Everything pushed is
world-readable and stays in git history forever, even after a later "removed
the PII" commit. Treat every commit and push as a publication step.

**Never commit or push PII.** PII is anything that identifies a real person
or their household:

- real names (first or last, and the person's own address block)
- personal email addresses and personal domains (not just the local part)
- street addresses, suburb/city/state, postcodes, phone numbers
- order, tracking or account ids tied to a real purchase
- raw webhook payloads, Home Assistant state exports, cluster dumps, logs or
  screenshots taken from real use

Merchant/platform addresses (`amazon.com.au`, `amazonses.com`,
`cloudmailin.net`) are fine — the person's identity is not.

Rules:

1. **Scrub at the source.** Redact before the data enters the repo, not
   afterwards. Placeholders to use: `user@example.com`, `Redacted Sender`,
   `Redacted`, `redacted-domain`, `Redacted – REDACTED`.
2. **Stage deliberately.** `git add` the paths you mean; never `git add -A` or
   `git add .` in a tree that holds raw payloads or dumps.
3. **Read the diff before committing.** `git diff --cached` — check every added
   line, including inside long JSON/HTML blobs and in the commit message.
   Fixtures and test payloads count as data, not just "code".
4. **Check before pushing.** Review `git log --oneline origin/main..HEAD` plus
   the staged content. A leak that reached the remote is published: scrub it
   and rewrite history — a follow-up commit does not unpublish anything.
5. **Leaks already in history.** Say so explicitly, then rewrite with
   `git filter-repo --path <path> --invert-paths` (or `--replace-text`) and
   force-push. Old blobs stay reachable by SHA and in forks/caches, so also
   treat the leaked identifier as public: rotate it if it is still in use.
6. **Dumps stay outside the repo.** Put raw payloads, HA exports and
   kube/cluster dumps in `/tmp` or elsewhere, and keep them out of
   `.gitignore`-tracked paths.

If asked to "just commit it" while the diff holds personal data, redact
first and say what you redacted.

## What this service is

A small Go HTTP service that receives CloudMailIn email webhooks and classifies
the email with a local LLM (llama.cpp server exposing an OpenAI-compatible
`/v1/chat/completions` API). It returns:

```json
{"classification":"delivered|not_delivered|order_received","provider":"Amazon","order_number":"250-1111111-1111111"}
```

- `delivered` — a completed, past-tense delivery confirmation (forwarded
  delivery notices count).
- `order_received` — an order confirmation (`Thanks for your order`,
  `Ordered: ...`), even if a progress tracker lists "Delivered" as a step.
- `not_delivered` — everything else: marketing, dispatch/customs notices,
  out-for-delivery, expected dates, failed attempts, ambiguous mail.

`provider` is the merchant/carrier short name. `order_number` is the merchant
order id, never a shipment tracking number.

The caller is Home Assistant (`rest_command`); the response drives package
notifications.

## Commands

Requires Go 1.25+.

```sh
cd ~/src/package-assistant
gofmt -w .
go vet ./...
go test ./...
go run .          # serves on :8080, needs a reachable LLM_API_URL
```

CI builds and pushes `ghcr.io/codingric/package-assistant:main` on every push
to `main` (`.github/workflows/docker-publish.yml`, multi-arch amd64/arm64).
The cluster deployment uses that floating `:main` tag with
`imagePullPolicy: Always`, so a `kubectl rollout restart` picks up new code.

## Layout

| Path                  | Purpose                                                                 |
| --------------------- | ----------------------------------------------------------------------- |
| `main.go`             | HTTP server, payload decoding, `/parse`, `/classify`, `/health`.        |
| `llm.go`              | LLM client, prompt, JSON schema, order-number grounding, HTML cleaning. |
| `llm_test.go`         | Unit tests with `httptest` fakes; no real inference.                    |
| `scripts/classify_mail.py` | Python reference client with the same prompt/schema/grounding.     |
| `fixtures/delivery.json`, `fixtures/ordered.json`, `fixtures/not-delivery.json`, `fixtures/shipped.json` | Real CloudMailIn fixtures (see Gotchas). |
| `Dockerfile`          | Static Go build, Alpine runtime, port 8080.                             |

The Go module path is `package-assistant` (formerly `pacakage-assistant`; fixed
in `go.mod`). Do not rename it unless you also update `go.mod` and any references.

## HTTP contract

| Path        | Method | Behaviour                                                                 |
| ----------- | ------ | ------------------------------------------------------------------------- |
| `/parse`    | POST   | `200` + JSON **only for `delivered`**; `400` for other classes; `502` on LLM failure. This gate is deliberate: non-deliveries must not trigger Home Assistant notifications. |
| `/classify` | POST   | `200` + JSON for all three classes; `502` on LLM failure.                  |
| `/health`   | GET    | `200 {"status":"ok"}` when the LLM `/v1/models` responds, `503` otherwise. |

Both webhook endpoints accept raw CloudMailIn JSON or `{"payload": {...}}`.
Inference is detached from the request context (`context.Background()`), so a
caller disconnect does not cancel an in-flight classification.

Do not change `/parse` to return `200` for `order_received` without confirming
the Home Assistant automation filters on `classification`.

## LLM contract and grounding

Prompt, response schema, and defaults all live in `llm.go`:

- `systemPrompt` — the three-class instructions.
- `mailResponseFormat` — llama.cpp `json_schema` with an enum and required
  `classification`, `provider`, `order_number`.
- `Classification*` constants — keep the enum, tests, README and Python script
  in sync when adding/renaming classes.
- `maxBodyChars` (12000) and `cleanBody` — strips images, links, HTML tags,
  URLs and non-ASCII before prompting.

**Order-number grounding is mandatory.** Small CPU models sometimes change a
digit, invent one, or copy trailing prose. `verifyOrderNumber`:

1. Accepts the model value only if it appears verbatim in the email.
2. Otherwise uses a single Amazon `250-1234567-1234567` match.
3. Otherwise extracts the identifier after `Order #` / `order number`.
4. Returns `""` when ambiguous.

**Classification grounding is mandatory too.** `verifyClassification`
downgrades a verdict the email does not support, and never upgrades one:

- `delivered` requires completed-delivery wording (`was delivered`,
  `delivered today`, `was left near the front door`) or a `Delivered:` subject.
- `order_received` requires order-placement wording (`Thanks for your order`)
  or an `Ordered:` subject.
- Anything else becomes `not_delivered`.

This is what keeps a package that is only **shipped and in transit** out of the
delivery notification. Such emails say "Your package was shipped!" and "Arriving
tomorrow", and their progress tracker lists "Ordered / Shipped / Out for
delivery / Delivered" — that last word is a step still to come, not a delivery
statement. The 2B VL, the 4B text and the 1.5B text model all call a shipped
parcel `delivered` without this guard.

Preserve or extend these tests in `llm_test.go`; do not weaken grounding.

`scripts/classify_mail.py` is the proven reference implementation used to
validate the deployed model. If you change the prompt/schema/grounding in Go,
mirror it there and rerun all fixtures.

## Testing

Tests use `httptest` servers and `stubClassifier`; they must never call the
real model. Run `go test ./...` before committing. Key patterns:

- `chatResponse(...)` wraps a model answer in a chat-completions envelope.
- `samplePayload()` builds a CloudMailIn payload.
- Handler tests cover delivery (`200`), rejected classes (`400`), LLM failure
  (`502`), bad/empty payloads (`400`), and method checks.

Fixtures live in `fixtures/` and hold the pure payload JSON. The wrapped
`{"payload": ...}` / string-encoded forms and the YAML fixture are no longer
used; all fixtures are decoded directly into the payload shape. Decode
defensively.

| Fixture            | Ground truth                                             |
| ------------------ | -------------------------------------------------------- |
| `delivery.json`    | `delivered`, order `250-1111111-1111111`                 |
| `ordered.json`     | `order_received`, order `250-2222222-2222222`           |
| `not-delivery.json`| `not_delivered`, no order                                |
| `shipped.json`     | `not_delivered`, order `250-3333333-3333333` (in transit) |

`shipped.json` is the regression case for the classification guard: its
progress tracker lists "Delivered" as a step, and both models call it
delivered without `verifyClassification`.

Fixture files must stay PII-free — see the strict PII rule under Gotchas. When
adding new fixtures, author them with redaction placeholders from the start.

## Cluster / runtime

The k3s cluster is reachable with the user's `kubectl` context (namespace
`default`). Relevant workloads:

| Workload              | Node        | Purpose                                                       |
| --------------------- | ----------- | ------------------------------------------------------------- |
| `llm-classifier`      | `node2`     | Old Qwen3-VL-2B (image + text), no longer used by the app.     |
| `llm-classifier-text` | `node3`     | LFM2-1.2B-Instruct classifier; the app's backend.              |
| `package-assistant`   | `orangepi5` | This service; image `ghcr.io/codingric/package-assistant:main`. |

The classifier manifest is at
`~/src/k3s/manifests/apps/llm-classifier-text.yaml` (deployment + ClusterIP
service). It pins node3 via `nodeSelector`, downloads the GGUF in an init
container to `/var/lib/rancher/k3s/storage/llm-classifier-text-models`, and
exposes `http://llm-classifier-text:8080/v1/chat/completions`.

Rancher Fleet syncs `~/src/k3s` (`manifests/apps`) to the cluster, so edit the
manifest, commit and push; `kubectl set env` alone is reverted. The live env is
`LLM_API_URL=http://llm-classifier-text:8080/v1/chat/completions` and
`LLM_MODEL=/models/LFM2-1.2B-Q4_K_M.gguf`.

Home Assistant's `rest_command` defaults to a 10s timeout and
`package_assistant` sets no override, so keep the classifier under ~10s per
email. LFM2-1.2B takes ~4-5s warm (median 4.6s over 73 real emails); the
previous Qwen2.5-1.5B took 5-8s, and the 4B took 16-20s and timed out. A cold
first request after a model restart can take ~13s.

Useful checks:

```sh
kubectl -n default get pods -o wide
kubectl -n default logs deploy/package-assistant --tail=50
kubectl -n default port-forward svc/llm-classifier-text 18080:8080
python3 scripts/classify_mail.py fixtures/delivery.json fixtures/not-delivery.json fixtures/ordered.json
```

There is no manifest for the `package-assistant` Deployment in this repo; it is
managed directly in the cluster. Do not assume `kubectl apply` round-trips it.

## Gotchas

- **Strict PII rule for fixtures.** `fixtures/*.json` must never contain
  personally identifiable information (PII): real email addresses (personal
  mailboxes, recipient addresses, human senders), real personal names (first or
  last), home addresses, phone numbers, or personal locations (city/state).
  Use neutral placeholders instead: `user@example.com`, `Redacted Sender`,
  `Redacted`, `redacted-domain`, `Redacted – REDACTED`. Merchant service
  addresses/domains (e.g. `amazon.com.au`, `amazonses.com`, relay domains) are
  acceptable. Before committing any fixture change, scan for and scrub PII
  (names, emails, addresses, locations, phones). Never paste real payloads into
  the repo. See "PII policy" above — the rule covers every file and every push,
  not just fixtures.
- The model returns JSON via constrained decoding, but still validate and trim
  code fences/prose.
- `classification` is validated against the three constants; unknown values are
  an error (`502`), not silently downgraded.
- Keep `LLM_MODEL` aligned with the deployment's `--model` path when switching
  backends; llama.cpp expects the loaded model id.
- The app only decodes `headers.from`, `headers.subject` and `html` from
  CloudMailIn; `plain` is ignored by the Go service (the Python script prefers
  it).
- `/health` only checks HTTP 200 from `/v1/models`; it does not run inference.
- Never commit API keys. `LLM_API_KEY` is read from the environment only.
- The classifier hostPath is node-local. If you change the node pin or model,
  update the init container URL/destination and `--model` together.

## Agent checklist before finishing

1. `gofmt -w . && go vet ./... && go test ./...`
2. Update `README.md` and this file if endpoints, classes, defaults, or cluster
   wiring changed.
3. Keep `scripts/classify_mail.py` in sync with `llm.go`.
4. Confirm `/parse` still returns `200` only for `delivered`.
5. PII scan before commit: `git diff --cached` plus
   `grep -rniE '[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}|redacted-domain' \
   $(git diff --cached --name-only)` — every hit must be a placeholder
   (`user@example.com`, `redacted-domain`, `REDACTED`), never a real address
   or domain. Also `git log --oneline origin/main..HEAD` before pushing.
6. If deploying: push to `main` (CI image), then `kubectl rollout restart
   deploy/package-assistant`; verify with `/health` and a real CloudMailIn test.
