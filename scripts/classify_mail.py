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
- "order_received": the email confirms a new order was placed or received ("Thanks for your order", "Your order has been placed", subjects starting with "Ordered:"). It is NOT a delivery, even when an order-progress tracker lists "Delivered" as a step label.
- "not_delivered": everything else. This includes marketing or promotional emails, newsletters, shipping and dispatch notices, customs updates, "out for delivery", expected or estimated delivery dates, failed or missed delivery attempts, and anything ambiguous.

Extraction rules:
- provider: the merchant or carrier behind the email, normalised to a short name such as "Amazon", "AliExpress", "eBay", "Australia Post", "DHL" or "FedEx". Prefer the sender display name or domain. Use "" when unknown.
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
MAX_CHARS = 12000

# Amazon order ids look like 250-2222222-2222222.
AMAZON_ORDER = re.compile(r"\b\d{3}-\d{7}-\d{7}\b")
GENERIC_ORDER = re.compile(
    r"(?i)\border\s*(?:number|no\.?|#|id)\s*[:#-]?\s*([A-Z0-9][A-Z0-9-]{4,})"
)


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
    parsed["order_number"] = verify_order_number(parsed, user)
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
