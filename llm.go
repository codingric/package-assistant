package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/microcosm-cc/bluemonday"
)

const defaultLLMAPIURL = "http://llm-classifier-text:8080/v1/chat/completions"
const defaultLLMModel = "/models/Qwen3-4B-Instruct-2507-Q4_K_M.gguf"

// maxBodyChars bounds how much of the email body is sent to the model;
// long prompts dominate inference time on a small CPU-hosted model.
const maxBodyChars = 12000

// Classification values returned by the model.
const (
	ClassificationDelivered     = "delivered"
	ClassificationNotDelivered  = "not_delivered"
	ClassificationOrderReceived = "order_received"
)

const systemPrompt = `You classify inbound emails for a package tracking assistant.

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

CRITICAL for order_number: copy it character by character from the email and verify the exact same string appears in the email before answering. Locate the line containing "Order #" or "order number" and copy the identifier that follows it. Do not change, complete or guess any digit. If no order identifier is present, return "". Never return a tracking number.`

// mailResponseFormat constrains the model output via the llama.cpp
// json_schema response format.
var mailResponseFormat = responseFormat{
	Type: "json_schema",
	Schema: jsonSchema{
		Type: "object",
		Properties: map[string]any{
			"classification": map[string]any{
				"type": "string",
				"enum": []string{
					ClassificationDelivered,
					ClassificationNotDelivered,
					ClassificationOrderReceived,
				},
			},
			"provider":     map[string]string{"type": "string"},
			"order_number": map[string]string{"type": "string"},
		},
		Required:             []string{"classification", "provider", "order_number"},
		AdditionalProperties: false,
	},
}

// MailInfo is the structured classification extracted by the LLM.
type MailInfo struct {
	Classification string `json:"classification"`
	Provider       string `json:"provider"`
	OrderNumber    string `json:"order_number"`
}

// IsDelivered reports whether the email confirms a completed delivery.
func (m *MailInfo) IsDelivered() bool {
	return m.Classification == ClassificationDelivered
}

// Classifier classifies an email and extracts its merchant details.
type Classifier interface {
	Classify(ctx context.Context, payload CloudMailInPayload) (*MailInfo, error)
	Healthy(ctx context.Context) error
}

// LLMClient classifies emails via an OpenAI-compatible chat completions endpoint (llama.cpp server).
type LLMClient struct {
	apiURL     string
	model      string
	apiKey     string
	httpClient *http.Client
}

// NewLLMClientFromEnv builds an LLMClient configured from the environment:
// LLM_API_URL, LLM_MODEL and LLM_API_KEY (all optional).
func NewLLMClientFromEnv() *LLMClient {
	return &LLMClient{
		apiURL:     getenv("LLM_API_URL", defaultLLMAPIURL),
		model:      getenv("LLM_MODEL", defaultLLMModel),
		apiKey:     os.Getenv("LLM_API_KEY"),
		httpClient: &http.Client{Timeout: 120 * time.Second},
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type jsonSchema struct {
	Type                 string         `json:"type"`
	Properties           map[string]any `json:"properties"`
	Required             []string       `json:"required"`
	AdditionalProperties bool           `json:"additionalProperties"`
}

type responseFormat struct {
	Type   string     `json:"type"`
	Schema jsonSchema `json:"schema"`
}

type chatCompletionRequest struct {
	Model          string         `json:"model"`
	Messages       []chatMessage  `json:"messages"`
	Temperature    float64        `json:"temperature"`
	MaxTokens      int            `json:"max_tokens"`
	ResponseFormat responseFormat `json:"response_format"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Classify sends the email to the LLM and parses its verdict.
func (c *LLMClient) Classify(ctx context.Context, payload CloudMailInPayload) (*MailInfo, error) {
	emailBody := cleanBody(payload)
	user := fmt.Sprintf("From: %s\nSubject: %s\nBody:\n%s",
		payload.Headers.From, payload.Headers.Subject, emailBody)

	reqBody := chatCompletionRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: user},
		},
		Temperature:    0,
		MaxTokens:      200,
		ResponseFormat: mailResponseFormat,
	}
	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("encoding request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling LLM API: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading LLM API response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("LLM API returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var completion chatCompletionResponse
	if err := json.Unmarshal(body, &completion); err != nil {
		return nil, fmt.Errorf("decoding LLM API response: %w", err)
	}
	if completion.Error != nil {
		return nil, fmt.Errorf("LLM API error: %s", completion.Error.Message)
	}
	if len(completion.Choices) == 0 {
		return nil, fmt.Errorf("LLM API returned no choices")
	}

	info, err := parseMailInfo(completion.Choices[0].Message.Content)
	if err != nil {
		return nil, err
	}
	info.OrderNumber = verifyOrderNumber(info.OrderNumber, payload.Headers.Subject+"\n"+emailBody)
	info.Classification = verifyClassification(info.Classification, payload.Headers.Subject, emailBody)
	return info, nil
}

// completedDeliveryRegex matches wording that reports a completed delivery.
// Past-tense wording is required on purpose: an order-progress tracker lists
// "Delivered" as one of its step labels ("Ordered / Shipped / Out for
// delivery / Delivered"), and that bare label is not a delivery statement.
var completedDeliveryRegex = regexp.MustCompile(`(?i)\b(?:has been|have been|had been|was|were|is)\s+delivered\b|\bdelivered\s+(?:today|yesterday|on\s+\w+)\b|\b(?:was|were)\s+left\b|\bdelivery\s+(?:confirmed|completed)\b`)

// orderPlacedRegex matches wording that reports a new order being placed.
var orderPlacedRegex = regexp.MustCompile(`(?i)\bthanks for your order\b|\byour order (?:has been|has|was|is) (?:placed|received|confirmed)\b|\bwe(?:'ve| have) received your order\b|\border (?:received|confirmed)\b`)

// verifyClassification downgrades a verdict the email does not support.
//
// A "delivered" verdict needs completed-delivery wording. A shipping notice
// ("Your package was shipped!", "Arriving tomorrow") and a tracker that lists
// "Delivered" as a step are not deliveries, and a small model often reads
// them as such.
//
// A "order_received" verdict needs order-placement wording, so a dispatch
// notice is not mistaken for an order confirmation.
//
// Verdicts are never upgraded: only the model can mark a delivery.
func verifyClassification(classification, subject, body string) string {
	text := subject + "\n" + body
	switch classification {
	case ClassificationDelivered:
		if !completedDeliveryRegex.MatchString(text) && !hasSubjectPrefix(subject, "delivered") {
			return ClassificationNotDelivered
		}
	case ClassificationOrderReceived:
		if !orderPlacedRegex.MatchString(text) && !hasSubjectPrefix(subject, "ordered") {
			return ClassificationNotDelivered
		}
	}
	return classification
}

// hasSubjectPrefix reports whether the subject starts with the given word,
// ignoring a "Fwd:"/"Re:" prefix.
func hasSubjectPrefix(subject, word string) bool {
	subject = strings.TrimSpace(subject)
	for _, prefix := range []string{"fwd:", "fw:", "re:"} {
		if len(subject) >= len(prefix) && strings.EqualFold(subject[:len(prefix)], prefix) {
			subject = strings.TrimSpace(subject[len(prefix):])
			break
		}
	}
	return len(subject) >= len(word) && strings.EqualFold(subject[:len(word)], word)
}

// Amazon order ids look like 250-2222222-2222222.
var amazonOrderRegex = regexp.MustCompile(`\b\d{3}-\d{7}-\d{7}\b`)

// genericOrderRegex captures the identifier after "Order #", "order number"
// and similar labels. It ends on a digit so trailing prose concatenated by
// tag stripping (for example "5231034Track") is not included.
var genericOrderRegex = regexp.MustCompile(`(?i)\border\s*(?:number|no\.?|#|id)\s*[:#-]?\s*([A-Z0-9-]{3,}[0-9])`)

// verifyOrderNumber keeps the model's order number only when it appears
// verbatim in the email. Small CPU models occasionally change or invent a
// digit, so an ungrounded value is discarded and the order number is read
// deterministically from the email instead. Ambiguous emails yield "" rather
// than a guess.
func verifyOrderNumber(modelValue, emailText string) string {
	value := strings.TrimSpace(modelValue)
	if value != "" && strings.Contains(normalizeForMatch(emailText), normalizeForMatch(value)) {
		return value
	}

	amazon := uniqueStrings(amazonOrderRegex.FindAllString(emailText, -1))
	if len(amazon) == 1 {
		return amazon[0]
	}

	candidates := append([]string{}, amazon...)
	for _, match := range genericOrderRegex.FindAllStringSubmatch(emailText, -1) {
		candidates = append(candidates, match[1])
	}
	candidates = uniqueStrings(candidates)

	if len(candidates) == 1 {
		return candidates[0]
	}
	var amazonCandidates []string
	for _, candidate := range candidates {
		if amazonOrderRegex.MatchString(candidate) && amazonOrderRegex.FindString(candidate) == candidate {
			amazonCandidates = append(amazonCandidates, candidate)
		}
	}
	amazonCandidates = uniqueStrings(amazonCandidates)
	if len(amazonCandidates) == 1 {
		return amazonCandidates[0]
	}
	return ""
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

// normalizeForMatch lowercases and collapses whitespace so small formatting
// differences between the quote and the email do not defeat the match.
func normalizeForMatch(s string) string {
	return strings.ToLower(whitespaceRegex.ReplaceAllString(strings.TrimSpace(s), " "))
}

// Healthy reports whether the LLM API is reachable and serving, by querying
// its models endpoint.
func (c *LLMClient) Healthy(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.modelsURL(), nil)
	if err != nil {
		return fmt.Errorf("building health request: %w", err)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling LLM API: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("LLM API returned %s", resp.Status)
	}
	return nil
}

// modelsURL derives the models endpoint from the configured chat completions URL.
func (c *LLMClient) modelsURL() string {
	u, err := url.Parse(c.apiURL)
	if err != nil {
		return c.apiURL
	}
	u.Path = "/v1/models"
	u.RawQuery = ""
	return u.String()
}

// normalizeProvider strips any email address the model copied from the
// sender, leaving just the company name.
func normalizeProvider(provider string) string {
	provider = emailRegex.ReplaceAllString(provider, " ")
	provider = strings.Trim(provider, " \t<>()[]\"',;:-")
	return strings.TrimSpace(whitespaceRegex.ReplaceAllString(provider, " "))
}

// parseMailInfo unmarshals the model output, tolerating markdown code fences
// or surrounding prose.
func parseMailInfo(content string) (*MailInfo, error) {
	content = strings.TrimSpace(content)
	if i := strings.Index(content, "{"); i >= 0 {
		content = content[i:]
	}
	if i := strings.LastIndex(content, "}"); i >= 0 {
		content = content[:i+1]
	}

	var info MailInfo
	if err := json.Unmarshal([]byte(content), &info); err != nil {
		return nil, fmt.Errorf("parsing LLM result: %w", err)
	}

	info.Classification = strings.TrimSpace(info.Classification)
	info.Provider = normalizeProvider(info.Provider)
	info.OrderNumber = strings.TrimSpace(info.OrderNumber)
	switch info.Classification {
	case ClassificationDelivered, ClassificationNotDelivered, ClassificationOrderReceived:
	default:
		return nil, fmt.Errorf("LLM returned unknown classification %q", info.Classification)
	}
	return &info, nil
}

var (
	emailRegex      = regexp.MustCompile(`(?i)(?:mailto:)?[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	whitespaceRegex = regexp.MustCompile(`\s+`)
	imgTagRegex     = regexp.MustCompile(`(?i)<img\b[^>]*>`)
	anchorTagRegex  = regexp.MustCompile(`(?i)</?a\b[^>]*>`)
	urlRegex        = regexp.MustCompile(`(?i)(https?://|www\.)\S+`)
)

// cleanBody strips HTML tags, images, links and non-ASCII characters, then
// collapses whitespace to keep the prompt small and reduce token usage.
func cleanBody(payload CloudMailInPayload) string {
	text := payload.HTML
	text = imgTagRegex.ReplaceAllString(text, " ")
	text = anchorTagRegex.ReplaceAllString(text, " ")
	sanitized := bluemonday.StrictPolicy().Sanitize(text)
	sanitized = urlRegex.ReplaceAllString(sanitized, " ")
	ascii := strings.Map(func(r rune) rune {
		if r >= 32 && r <= 126 {
			return r
		}
		return -1
	}, sanitized)
	clean := strings.TrimSpace(whitespaceRegex.ReplaceAllString(ascii, " "))
	if runes := []rune(clean); len(runes) > maxBodyChars {
		clean = string(runes[:maxBodyChars])
	}
	return clean
}
