package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func chatResponse(content string) string {
	resp := map[string]any{
		"choices": []map[string]any{
			{"message": map[string]string{"role": "assistant", "content": content}},
		},
	}
	data, _ := json.Marshal(resp)
	return string(data)
}

func testClient(t *testing.T, handler http.Handler) *LLMClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &LLMClient{
		apiURL:     server.URL,
		model:      "test-model",
		httpClient: server.Client(),
	}
}

func samplePayload() CloudMailInPayload {
	var p CloudMailInPayload
	p.Headers.From = "Amazon.com.au <auto-confirm@amazon.com.au>"
	p.Headers.Subject = "Delivered: Your package"
	p.HTML = `<html><body><p>Hi Redacted,</p><p>Your order # <b>250-1111111-1111111</b> has been delivered!</p></body></html>`
	return p
}

func TestCleanBody_StripsLinksImagesAndNonASCII(t *testing.T) {
	p := CloudMailInPayload{}
	p.HTML = `<html><body>` +
		`<p>Hi 📦 Redacted,</p>` +
		`<img src="https://tracker.example.com/pixel.gif" alt="">` +
		`<p>Your package <a href="https://track.example.com/ABC123?utm=long">3781053936972</a> ` +
		`was delivered. Track at https://track.example.com/ABC123</p>` +
		`</body></html>`

	clean := cleanBody(p)

	assert.Contains(t, clean, "3781053936972")
	assert.Contains(t, clean, "was delivered")
	assert.NotContains(t, clean, "<")
	assert.NotContains(t, clean, "http")
	assert.NotContains(t, clean, "pixel.gif")
	assert.NotContains(t, clean, "📦")
	for _, r := range clean {
		assert.Less(t, r, rune(127), "non-ASCII rune %q left in body", r)
	}
}

func TestLLMClient_ClassifyDelivered(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Amazon","order_number":"250-1111111-1111111"}`)))
	}))

	info, err := client.Classify(context.Background(), samplePayload())
	require.NoError(t, err)
	assert.Equal(t, ClassificationDelivered, info.Classification)
	assert.True(t, info.IsDelivered())
	assert.Equal(t, "Amazon", info.Provider)
	assert.Equal(t, "250-1111111-1111111", info.OrderNumber)
}

func TestLLMClient_ClassifyOrderReceived(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"order_received","provider":"eBay","order_number":"ABC-12345"}`)))
	}))

	p := samplePayload()
	p.Headers.From = "eBay <ebay@ebay.com>"
	p.HTML = `<p>Thanks for your order. Your order number is ABC-12345.</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, ClassificationOrderReceived, info.Classification)
	assert.False(t, info.IsDelivered())
	assert.Equal(t, "eBay", info.Provider)
	assert.Equal(t, "ABC-12345", info.OrderNumber)
}

func TestLLMClient_ClassifyNotDelivered(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"not_delivered","provider":"Amazon","order_number":""}`)))
	}))

	info, err := client.Classify(context.Background(), samplePayload())
	require.NoError(t, err)
	assert.Equal(t, ClassificationNotDelivered, info.Classification)
	assert.False(t, info.IsDelivered())
}

func TestLLMClient_RepairsHallucinatedOrderNumber(t *testing.T) {
	// The model changed one digit; the email's order number must win.
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Amazon","order_number":"250-2222223-2222222"}`)))
	}))

	p := samplePayload()
	p.HTML = `<p>Your order # 250-2222222-2222222 has been delivered.</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, "250-2222222-2222222", info.OrderNumber)
}

func TestLLMClient_TrimsTrailingProseFromModelOrderNumber(t *testing.T) {
	// Tag stripping can concatenate "Track" onto the id; the model may copy
	// it. The grounded value must still be extracted.
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"DHL","order_number":"ABC12345Track"}`)))
	}))

	p := samplePayload()
	p.Headers.From = "DHL <noreply@dhl.com>"
	p.HTML = `<p>Order number ABC12345 Track package</p><p>Your parcel was delivered.</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, "ABC12345", info.OrderNumber)
}

func TestLLMClient_AmbiguousOrderNumbersBecomeEmpty(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Amazon","order_number":"999-9999999-9999999"}`)))
	}))

	p := samplePayload()
	p.HTML = `<p>Order # 250-1111111-1111111 and order # 251-1111111-2222222 are both delivered.</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, "", info.OrderNumber)
}

func TestLLMClient_NoOrderNumber(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Australia Post","order_number":""}`)))
	}))

	p := samplePayload()
	p.HTML = `<p>Your parcel was delivered and left at reception.</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, "", info.OrderNumber)
}

func TestLLMClient_ClassifyToleratesCodeFences(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse("```json\n{\"classification\":\"order_received\",\"provider\":\"Amazon\",\"order_number\":\"250-2222222-2222222\"}\n```")))
	}))

	p := samplePayload()
	p.HTML = `<p>Thanks for your order. Order # 250-2222222-2222222</p>`

	info, err := client.Classify(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, ClassificationOrderReceived, info.Classification)
	assert.Equal(t, "250-2222222-2222222", info.OrderNumber)
}

func TestLLMClient_RequestFormat(t *testing.T) {
	var gotAuth string
	var gotBody []byte
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Amazon","order_number":"250-1111111-1111111"}`)))
	}))
	client.apiKey = "secret"

	_, err := client.Classify(context.Background(), samplePayload())
	require.NoError(t, err)

	assert.Equal(t, "Bearer secret", gotAuth)

	var req chatCompletionRequest
	require.NoError(t, json.Unmarshal(gotBody, &req))
	assert.Equal(t, "test-model", req.Model)
	assert.Equal(t, float64(0), req.Temperature)
	assert.Equal(t, 200, req.MaxTokens)
	assert.Equal(t, "json_schema", req.ResponseFormat.Type)
	assert.Equal(t, "object", req.ResponseFormat.Schema.Type)
	assert.ElementsMatch(t,
		[]string{"classification", "provider", "order_number"},
		req.ResponseFormat.Schema.Required)
	assert.False(t, req.ResponseFormat.Schema.AdditionalProperties)

	classification, ok := req.ResponseFormat.Schema.Properties["classification"].(map[string]any)
	require.True(t, ok)
	assert.ElementsMatch(t,
		[]any{ClassificationDelivered, ClassificationNotDelivered, ClassificationOrderReceived},
		classification["enum"])

	require.Len(t, req.Messages, 2)
	assert.Equal(t, "system", req.Messages[0].Role)
	assert.Equal(t, "user", req.Messages[1].Role)

	user := req.Messages[1].Content
	assert.Contains(t, user, "Amazon.com.au")
	assert.Contains(t, user, "Delivered: Your package")
	assert.Contains(t, user, "250-1111111-1111111")
	assert.NotContains(t, user, "<b>", "HTML tags should be stripped from the body")
}

func TestLLMClient_ClassifyAPIError(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model overloaded", http.StatusServiceUnavailable)
	}))

	_, err := client.Classify(context.Background(), samplePayload())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
}

func TestLLMClient_ClassifyInvalidJSON(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse("I could not determine that.")))
	}))

	_, err := client.Classify(context.Background(), samplePayload())
	require.Error(t, err)
}

func TestLLMClient_ClassifyUnknownClassification(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"maybe","provider":"","order_number":""}`)))
	}))

	_, err := client.Classify(context.Background(), samplePayload())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown classification")
}

func TestNewLLMClientFromEnv_Defaults(t *testing.T) {
	t.Setenv("LLM_API_URL", "")
	t.Setenv("LLM_MODEL", "")
	t.Setenv("LLM_API_KEY", "")

	client := NewLLMClientFromEnv()
	assert.Equal(t, "http://llm-classifier-text:8080/v1/chat/completions", client.apiURL)
	assert.Equal(t, "/models/Qwen3-4B-Instruct-2507-Q4_K_M.gguf", client.model)
	assert.Equal(t, "", client.apiKey)
}

func TestNewLLMClientFromEnv_Overrides(t *testing.T) {
	t.Setenv("LLM_API_URL", "http://example.test/v1/chat/completions")
	t.Setenv("LLM_MODEL", "custom-model")
	t.Setenv("LLM_API_KEY", "secret")

	client := NewLLMClientFromEnv()
	assert.Equal(t, "http://example.test/v1/chat/completions", client.apiURL)
	assert.Equal(t, "custom-model", client.model)
	assert.Equal(t, "secret", client.apiKey)
}

type stubClassifier struct {
	info      *MailInfo
	err       error
	healthErr error
}

func (s stubClassifier) Classify(_ context.Context, _ CloudMailInPayload) (*MailInfo, error) {
	return s.info, s.err
}

func (s stubClassifier) Healthy(_ context.Context) error {
	return s.healthErr
}

func deliveredInfo() *MailInfo {
	return &MailInfo{
		Classification: ClassificationDelivered,
		Provider:       "Amazon",
		OrderNumber:    "250-1111111-1111111",
	}
}

func postPayload(t *testing.T, handler http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(samplePayload())
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestHandler_Delivery(t *testing.T) {
	handler := makeParseHandler(stubClassifier{info: deliveredInfo()})

	rec := postPayload(t, handler)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp MailInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ClassificationDelivered, resp.Classification)
	assert.Equal(t, "Amazon", resp.Provider)
	assert.Equal(t, "250-1111111-1111111", resp.OrderNumber)
}

func TestHandler_WrappedPayload(t *testing.T) {
	handler := makeParseHandler(stubClassifier{info: deliveredInfo()})

	body, _ := json.Marshal(map[string]any{"payload": samplePayload()})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"order_number":"250-1111111-1111111"`)
}

func TestHandler_OrderReceivedRejected(t *testing.T) {
	handler := makeParseHandler(stubClassifier{info: &MailInfo{
		Classification: ClassificationOrderReceived,
		Provider:       "Amazon",
		OrderNumber:    "250-2222222-2222222",
	}})

	rec := postPayload(t, handler)
	assert.Equal(t, http.StatusBadRequest, rec.Code,
		"order confirmations must not trigger the delivery notification")
}

func TestHandler_NotDeliveredRejected(t *testing.T) {
	handler := makeParseHandler(stubClassifier{info: &MailInfo{Classification: ClassificationNotDelivered}})

	rec := postPayload(t, handler)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestHandler_ClassifierError(t *testing.T) {
	handler := makeParseHandler(stubClassifier{err: errors.New("LLM unreachable")})

	rec := postPayload(t, handler)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestHandler_BadJSON(t *testing.T) {
	handler := makeParseHandler(stubClassifier{})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{not json"))
	rec := httptest.NewRecorder()
	handler(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

type spyClassifier struct {
	called bool
}

func (s *spyClassifier) Classify(_ context.Context, _ CloudMailInPayload) (*MailInfo, error) {
	s.called = true
	return &MailInfo{}, nil
}

func (s *spyClassifier) Healthy(_ context.Context) error {
	return nil
}

func TestHandler_EmptyPayloadRejected(t *testing.T) {
	spy := &spyClassifier{}
	handler := makeParseHandler(spy)

	req := httptest.NewRequest(http.MethodPost, "/parse", strings.NewReader("{}"))
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.False(t, spy.called, "empty payload must not reach the LLM")
}

func TestHandler_MethodNotAllowed(t *testing.T) {
	handler := makeParseHandler(stubClassifier{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestClassifyHandler_ReturnsEveryClass(t *testing.T) {
	cases := []*MailInfo{
		deliveredInfo(),
		{Classification: ClassificationOrderReceived, Provider: "eBay", OrderNumber: "ABC-12345"},
		{Classification: ClassificationNotDelivered, Provider: "Amazon"},
	}
	for _, info := range cases {
		t.Run(info.Classification, func(t *testing.T) {
			handler := makeClassifyHandler(stubClassifier{info: info})
			rec := postPayload(t, handler)

			assert.Equal(t, http.StatusOK, rec.Code)

			var resp MailInfo
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, info.Classification, resp.Classification)
			assert.Equal(t, info.Provider, resp.Provider)
			assert.Equal(t, info.OrderNumber, resp.OrderNumber)
		})
	}
}

func TestClassifyHandler_ClassifierError(t *testing.T) {
	handler := makeClassifyHandler(stubClassifier{err: errors.New("LLM unreachable")})

	rec := postPayload(t, handler)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestClassifyHandler_MethodNotAllowed(t *testing.T) {
	handler := makeClassifyHandler(stubClassifier{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestHealthHandler_OK(t *testing.T) {
	handler := makeHealthHandler(stubClassifier{})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"status":"ok"`)
}

func TestHealthHandler_LLMUnavailable(t *testing.T) {
	handler := makeHealthHandler(stubClassifier{healthErr: errors.New("connection refused")})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestHealthHandler_MethodNotAllowed(t *testing.T) {
	handler := makeHealthHandler(stubClassifier{})

	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestLLMClient_Healthy(t *testing.T) {
	var gotPath, gotMethod, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(server.Close)
	client := &LLMClient{
		apiURL:     server.URL + "/v1/chat/completions",
		model:      "test-model",
		apiKey:     "secret",
		httpClient: server.Client(),
	}

	require.NoError(t, client.Healthy(context.Background()))
	assert.Equal(t, "/v1/models", gotPath)
	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, "Bearer secret", gotAuth)
}

func TestLLMClient_HealthyUnavailable(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "loading model", http.StatusServiceUnavailable)
	}))

	require.Error(t, client.Healthy(context.Background()))
}

// loadCloudMailInFixture reads a CloudMailIn fixture from the fixtures/
// directory. Fixtures hold the pure payload JSON that the app decodes into a
// CloudMailInPayload; wrapped or string-encoded envelope forms are not used
// here.
func loadCloudMailInFixture(t *testing.T, name string) CloudMailInPayload {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("fixtures", name))
	require.NoError(t, err)
	var payload CloudMailInPayload
	require.NoError(t, json.Unmarshal(data, &payload))
	return payload
}

func TestLLMClient_DeliveryFixture(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"delivered","provider":"Amazon","order_number":"250-1111111-1111111"}`)))
	}))

	info, err := client.Classify(context.Background(), loadCloudMailInFixture(t, "delivery.json"))
	require.NoError(t, err)

	assert.Equal(t, ClassificationDelivered, info.Classification)
	assert.True(t, info.IsDelivered())
	assert.Equal(t, "Amazon", info.Provider)
	assert.Equal(t, "250-1111111-1111111", info.OrderNumber)
}

func TestLLMClient_OrderFixture(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"order_received","provider":"Amazon","order_number":"250-2222222-2222222"}`)))
	}))

	info, err := client.Classify(context.Background(), loadCloudMailInFixture(t, "ordered.json"))
	require.NoError(t, err)

	assert.Equal(t, ClassificationOrderReceived, info.Classification)
	assert.False(t, info.IsDelivered())
	assert.Equal(t, "Amazon", info.Provider)
	assert.Equal(t, "250-2222222-2222222", info.OrderNumber)
}

func TestLLMClient_NotDeliveryFixture(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(chatResponse(`{"classification":"not_delivered","provider":"Amazon","order_number":""}`)))
	}))

	info, err := client.Classify(context.Background(), loadCloudMailInFixture(t, "not-delivery.json"))
	require.NoError(t, err)

	assert.Equal(t, ClassificationNotDelivered, info.Classification)
	assert.False(t, info.IsDelivered())
}

// A shipping notice is neither a delivery nor an order confirmation. The
// tracker widget in these emails lists "Delivered" as one of its step labels,
// which is not a delivery statement.
func TestLLMClient_ShippedFixtureIsNotADelivery(t *testing.T) {
	payload := loadCloudMailInFixture(t, "shipped.json")

	for _, claimed := range []string{ClassificationDelivered, ClassificationOrderReceived} {
		client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(chatResponse(`{"classification":"` + claimed + `","provider":"Amazon","order_number":"250-3333333-3333333"}`)))
		}))

		info, err := client.Classify(context.Background(), payload)
		require.NoError(t, err)

		assert.Equal(t, ClassificationNotDelivered, info.Classification,
			"model claimed %q; a shipped package must not be reported as delivered", claimed)
		assert.False(t, info.IsDelivered())
		assert.Equal(t, "250-3333333-3333333", info.OrderNumber)
	}
}

func TestVerifyClassification(t *testing.T) {
	tracker := "Ordered Shipped Out for delivery Delivered Arriving tomorrow"

	tests := []struct {
		name           string
		classification string
		subject        string
		body           string
		want           string
	}{
		{"delivered stays delivered", ClassificationDelivered,
			"Delivered: 'Your package'", "Your package was delivered! Delivered today", ClassificationDelivered},
		{"forwarded delivery stays delivered", ClassificationDelivered,
			"Fwd: Delivered: 'Your package'", "Your package was delivered!", ClassificationDelivered},
		{"tracker label is not a delivery", ClassificationDelivered,
			"Shipped: 'Your package'", tracker, ClassificationNotDelivered},
		{"shipped notice is not a delivery", ClassificationDelivered,
			"Shipped: 'Your package'", "Your package was shipped! " + tracker, ClassificationNotDelivered},
		{"arriving tomorrow is not a delivery", ClassificationDelivered,
			"Arriving tomorrow", "Your package is on its way and will arrive tomorrow", ClassificationNotDelivered},
		{"out for delivery is not a delivery", ClassificationDelivered,
			"Out for delivery", "Your package is out for delivery", ClassificationNotDelivered},
		{"order stays order_received", ClassificationOrderReceived,
			"Ordered: 'Your package'", "Thanks for your order!", ClassificationOrderReceived},
		{"order without confirmation wording is not order_received", ClassificationOrderReceived,
			"Shipped: 'Your package'", "Your package was shipped! " + tracker, ClassificationNotDelivered},
		{"not_delivered is never upgraded", ClassificationNotDelivered,
			"Delivered: 'Your package'", "Your package was delivered!", ClassificationNotDelivered},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, verifyClassification(tt.classification, tt.subject, tt.body))
		})
	}
}

func TestNormalizeProvider(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"Amazon", "Amazon"},
		{"Amazon <no-reply@amazon.com>", "Amazon"},
		{`"eBay" <ebay@ebay.com>`, "eBay"},
		{"Australia Post (no-reply@auspost.com.au)", "Australia Post"},
		{"mailto:no-reply@dhl.com", ""},
		{"no-reply@amazon.com", ""},
		{"  DHL  ", "DHL"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, normalizeProvider(tt.in), "input %q", tt.in)
	}
}
