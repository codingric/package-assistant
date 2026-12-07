#!/usr/bin/env python3
"""Classify a CloudMailIn payload with the llm-classifier-text deployment.

Usage:
    python3 scripts/classify_mail.py fixtures/delivery.json [more.json ...]

Environment:
    CLASSIFIER_URL  chat completions endpoint
                    (default http://localhost:18080/v1/chat/completions)
    CLASSIFIER_MODEL  model id sent to llama.cpp
                    (default /models/Qwen3-4B-Instruct-2507-Q4_K_M.gguf)
"""

import html
import json
import os
import re
import sys
import urllib.request

DEFAULT_URL = "http://localhost:18080/v1/chat/completions"
DEFAULT_MODEL = "/models/Qwen3-4B-Instruct-2507-Q4_K_M.gguf"

SYSTEM_PROMPT = """You classify inbound emails for a package tracking assistant.

Choose exactly one label:
- "delivered": the email confirms a package has already been delivered to the recipient. This must be a completed, past-tense delivery event ("has been delivered", "was delivered", "delivered today", "left at the front door"). A forwarded delivery notification counts too.
- "order_received": the email confirms a NEW order was placed ("Thanks for your order", "Your order has been placed", "we have received your order", subjects starting with "Ordered:"). A shipping notice ("Shipped:", "Your package was shipped", "Arriving tomorrow") is NOT an order confirmation.
- "not_delivered": everything else. This includes marketing or promotional emails, newsletters, shipping and dispatch notices ("Shipped:", "Your package was shipped", "Arriving <date>", "Out for delivery", "On the way"), customs updates, expected or estimated delivery dates, failed or missed delivery attempts, and anything ambiguous.

Tracker rule: an order-progress tracker that lists the steps "Ordered / Shipped / Out for delivery / Delivered" shows the steps still to come; those labels are not statements of fact. Classify by what the email itself says: "Your package was shipped!" means shipped, "Thanks for your order!" means the order was placed.

Extraction rules:
- provider: the merchant or carrier behind the email, normalised to a short company name such as "Amazon", "AliExpress", "eBay", "Australia Post", "DHL" or "FedEx". Prefer the sender display name; never include an email address or a person's name. Use "" when unknown.
- order_number: the merchant's order identifier exactly as written (for example "250-2222222-2222222"), or "" when the email has none. Never put a shipment tracking number here.
- Copy values verbatim from the email; never invent or paraphrase them.
- Respond with a single JSON object only.

CRITICAL for order_number: copy it character by character from the email and verify the exact same string appears in the email before answering. Locate the line containing "Order #" or "order number" and copy the identifier that follows it. Do not change, complete or guess any digit. If no order identifier is present, return "". Never return a tracking number."""

RESPONSE_FORMAT = {
    "type": "json_schema",
    "schema": {
        "type": "object",
        "properties": {
            "classification": {
                "type": "string",
                "enum": ["delivered", "not_delivered", "order_received"],
            },
            "provider": {"type": "string"},
            "order_number": {"type": "string"},
        },
        "required": ["classification", "provider", "order_number"],
        "additionalProperties": False,
    },
}

IMG_TAG = re.compile(r"(?is)<img\b[^>]*>")
ANCHOR_TAG = re.compile(r"(?is)</?a\b[^>]*>")
URL = re.compile(r"(?i)(https?://|www\.)\S+")
TAG = re.compile(r"(?is)<[^>]+>")
WS = re.compile(r"\s+")
EMAIL = re.compile(r"(?i)(?:mailto:)?[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}")
MAX_CHARS = 12000

# Amazon order ids look like 250-2222222-2222222.
AMAZON_ORDER = re.compile(r"\b\d{3}-\d{7}-\d{7}\b")
GENERIC_ORDER = re.compile(
    r"(?i)\border\s*(?:number|no\.?|#|id)\s*[:#-]?\s*([A-Z0-9][A-Z0-9-]{4,})"
)

# Completed-delivery wording. Past tense is required on purpose: an
# order-progress tracker lists "Delivered" as one of its step labels, and that
# bare label is not a delivery statement.
COMPLETED_DELIVERY = re.compile(
    r"(?i)\b(?:has been|have been|had been|was|were|is)\s+delivered\b"
    r"|\bdelivered\s+(?:today|yesterday|on\s+\w+)\b"
    r"|\b(?:was|were)\s+left\b"
    r"|\bdelivery\s+(?:confirmed|completed)\b"
)

# Wording that reports a new order being placed.
ORDER_PLACED = re.compile(
    r"(?i)\bthanks for your order\b"
    r"|\byour order (?:has been|has|was|is) (?:placed|received|confirmed)\b"
    r"|\bwe(?:'ve| have) received your order\b"
    r"|\border (?:received|confirmed)\b"
)


def has_subject_prefix(subject: str, word: str) -> bool:
    """Report whether the subject starts with the given word.

    A "Fwd:"/"Re:" prefix is ignored.
    """
    subject = subject.strip()
    for prefix in ("fwd:", "fw:", "re:"):
        if subject.lower().startswith(prefix):
            subject = subject[len(prefix) :].strip()
            break
    return subject.lower().startswith(word)


def verify_classification(classification: str, subject: str, body: str) -> str:
    """Downgrade a verdict the email does not support.

    A "delivered" verdict needs completed-delivery wording: a shipping notice
    ("Your package was shipped!", "Arriving tomorrow") and a tracker that
    lists "Delivered" as a step are not deliveries. A "order_received" verdict
    needs order-placement wording, so a dispatch notice is not mistaken for an
    order confirmation. Verdicts are never upgraded.
    """
    text = subject + "\n" + body
    if classification == "delivered":
        if not COMPLETED_DELIVERY.search(text) and not has_subject_prefix(
            subject, "delivered"
        ):
            return "not_delivered"
    elif classification == "order_received":
        if not ORDER_PLACED.search(text) and not has_subject_prefix(subject, "ordered"):
            return "not_delivered"
    return classification


def normalize(value: str) -> str:
    return WS.sub(" ", value.strip().lower())


def canonical_order(value: str) -> str:
    """Trim trailing prose that tag stripping can concatenate onto an id."""
    value = value.strip()
    value = re.sub(r"(?<=[0-9])[A-Za-z]+$", "", value)
    return value.rstrip(".,;:")


def verify_order_number(result: dict, text: str) -> str:
    """Keep the model's order number only when it appears in the email.

    Small CPU models occasionally change, invent or over-copy a digit, so an
    ungrounded value is discarded and the order number is read deterministically
    from the email instead. Ambiguous emails yield "" rather than a guess.
    """
    amazon = list(dict.fromkeys(m.group(0) for m in AMAZON_ORDER.finditer(text)))
    if len(amazon) == 1:
        return amazon[0]

    value = canonical_order(result.get("order_number", ""))
    if value and normalize(value) in normalize(text):
        return value

    candidates = []
    for match in AMAZON_ORDER.finditer(text):
        candidates.append(match.group(0))
    for match in GENERIC_ORDER.finditer(text):
        candidates.append(canonical_order(match.group(1)))
    unique = list(dict.fromkeys(candidates))

    if len(unique) == 1:
        return unique[0]
    amazon = [c for c in unique if AMAZON_ORDER.fullmatch(c)]
    if len(set(amazon)) == 1:
        return amazon[0]
    return ""


def normalize_provider(value: str) -> str:
    """Strip any email address so the provider is just the company name."""
    value = EMAIL.sub(" ", value)
    value = value.strip(" \t<>()[]\"',;:-")
    return WS.sub(" ", value).strip()


def clean_body(payload: dict) -> str:
    text = payload.get("plain") or payload.get("html") or ""
    if payload.get("plain"):
        text = TAG.sub(" ", text)
    text = IMG_TAG.sub(" ", text)
    text = ANCHOR_TAG.sub(" ", text)
    text = TAG.sub(" ", text)
    text = html.unescape(text)
    text = URL.sub(" ", text)
    text = "".join(c for c in text if 32 <= ord(c) <= 126)
    text = WS.sub(" ", text).strip()
    return text[:MAX_CHARS]


def load_payload(path: str) -> dict:
    with open(path, encoding="utf-8") as fh:
        data = json.load(fh)
    payload = data.get("payload", data)
    if isinstance(payload, str):
        payload = json.loads(payload)
    return payload


def classify(payload: dict) -> dict:
    body = clean_body(payload)
    headers = payload.get("headers", {})
    user = f"From: {headers.get('from', '')}\nSubject: {headers.get('subject', '')}\nBody:\n{body}"
    request = {
        "model": os.environ.get("CLASSIFIER_MODEL", DEFAULT_MODEL),
        "messages": [
            {"role": "system", "content": SYSTEM_PROMPT},
            {"role": "user", "content": user},
        ],
        "temperature": 0,
        "max_tokens": 200,
        "response_format": RESPONSE_FORMAT,
    }
    req = urllib.request.Request(
        os.environ.get("CLASSIFIER_URL", DEFAULT_URL),
        data=json.dumps(request).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=180) as resp:
        result = json.load(resp)

    content = result["choices"][0]["message"]["content"].strip()
    start, end = content.find("{"), content.rfind("}")
    if start >= 0 and end >= 0:
        content = content[start : end + 1]
    parsed = json.loads(content)
    parsed["provider"] = normalize_provider(parsed.get("provider", ""))
    parsed["order_number"] = verify_order_number(parsed, user)
    parsed["classification"] = verify_classification(
        parsed["classification"], headers.get("subject", ""), body
    )
    return parsed


def main() -> int:
    if len(sys.argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    for path in sys.argv[1:]:
        payload = load_payload(path)
        print(json.dumps({"file": path, **classify(payload)}, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
