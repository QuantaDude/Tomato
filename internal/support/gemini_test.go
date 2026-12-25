package support

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

// The Gemini client is pinned against a fake server through the real
// SDK: no real calls, but the wire shapes — store off, tool
// declarations, step history — are exactly what the provider receives.

// fakeGemini serves one scripted response body and records requests.
type fakeGemini struct {
	bodies    []string
	requests  []map[string]any
	responded int
}

func (f *fakeGemini) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the request: %v", err)
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("the request body is not JSON: %v", err)
		}
		f.requests = append(f.requests, body)
		index := f.responded % len(f.bodies)
		f.responded++
		bodyJSON := f.bodies[index]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bodyJSON))
	}
}

func newGeminiOverFake(t *testing.T, fake *fakeGemini) *GeminiModel {
	t.Helper()
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	return newGeminiModelAt(t, server.URL, "test-key", DefaultModel)
}

// newGeminiModelAt builds the Interactions client against a fake server,
// the same base-URL override the SDK's own tests use.
func newGeminiModelAt(t *testing.T, url, key, model string) *GeminiModel {
	t.Helper()
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      key,
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: url},
	})
	if err != nil {
		t.Fatalf("build the genai client: %v", err)
	}
	if model == "" {
		model = DefaultModel
	}
	return &GeminiModel{client: client, model: model}
}

func TestGeminiModelStoresNothingAndDeclaresTools(t *testing.T) {
	orderID := uuid.NewString()
	fake := &fakeGemini{bodies: []string{
		`{"id":"i1","status":"completed","steps":[
                        {"type":"model_output","content":[{"type":"text","text":"done"}]}]}`,
	}}
	model := newGeminiOverFake(t, fake)

	interaction, err := model.Create(context.Background(), RoundInput{
		OrderID: orderID, Steps: userQuestionSteps("where is my order?"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if interaction.OutputText == nil || *interaction.OutputText != "done" {
		t.Fatalf("output = %v, want the fake's text", interaction.OutputText)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(fake.requests))
	}
	request := fake.requests[0]
	// server-side storage must be off (section 10)
	if store, ok := request["store"].(bool); !ok || store {
		t.Errorf("store = %v, want false", request["store"])
	}
	if request["model"] != DefaultModel {
		t.Errorf("model = %v, want %s", request["model"], DefaultModel)
	}
	if instruction, _ := request["system_instruction"].(string); !strings.Contains(instruction, orderID) {
		t.Errorf("system instruction %q misses the order id", instruction)
	}
	tools, _ := request["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("tools = %d, want the five declarations", len(tools))
	}
	names := map[string]bool{}
	for _, tool := range tools {
		// the Function member marshals flat, with the type discriminant
		decl, _ := tool.(map[string]any)
		if name, _ := decl["name"].(string); name != "" {
			names[name] = true
		}
	}
	for _, want := range []string{toolListMyOrders, toolGetOrder,
		toolGetOrderTimeline, toolGetETA, toolClassifyDelay} {
		if !names[want] {
			t.Errorf("tool %q is missing from the request", want)
		}
	}
	// no tool declaration ever offers a customer id parameter
	for _, tool := range tools {
		decl, _ := tool.(map[string]any)
		params, _ := decl["parameters"].(map[string]any)
		if props, _ := params["properties"].(map[string]any); props != nil {
			if _, has := props["customer_id"]; has {
				t.Errorf("tool %v offers a customer_id parameter", decl["name"])
			}
		}
	}
}

// The round's zone reaches the system instruction, so the model knows
// which clock its tool times are on (DECISIONS 75).
func TestGeminiModelInstructionStatesTimezone(t *testing.T) {
	orderID := uuid.NewString()
	fake := &fakeGemini{bodies: []string{
		`{"id":"i1","status":"completed","steps":[
			{"type":"model_output","content":[{"type":"text","text":"done"}]}]}`,
	}}
	model := newGeminiOverFake(t, fake)
	if _, err := model.Create(context.Background(), RoundInput{
		OrderID: orderID, Timezone: "Asia/Kolkata",
		Steps: userQuestionSteps("where is my order?"),
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	instruction, _ := fake.requests[0]["system_instruction"].(string)
	if !strings.Contains(instruction, "Asia/Kolkata") {
		t.Errorf("system instruction %q should state the display zone", instruction)
	}
}

// userQuestionSteps wraps one question as the input history.
func userQuestionSteps(question string) []interactions.Step {
	return []interactions.Step{userStep(question)}
}

func TestGeminiModelDefaultModelWhenEmpty(t *testing.T) {
	model := newGeminiModelAt(t, "http://unused", "k", "")
	if model.model != DefaultModel {
		t.Errorf("model = %q, want %q", model.model, DefaultModel)
	}
}

func TestGeminiModelSurfacesErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad request"}}`))
	}))
	t.Cleanup(server.Close)
	model := newGeminiModelAt(t, server.URL, "k", DefaultModel)
	if _, err := model.Create(context.Background(), RoundInput{OrderID: "x"}); err == nil {
		t.Fatal("Create should surface the HTTP error")
	}
}

func TestGeminiModelParsesToolCalls(t *testing.T) {
	fake := &fakeGemini{bodies: []string{fmt.Sprintf(
		`{"id":"i1","status":"requires_action","steps":[%s]}`,
		callStep("c1", toolGetOrder, `{"order_id":"o1"}`)),
	}}
	model := newGeminiOverFake(t, fake)
	interaction, err := model.Create(context.Background(), RoundInput{
		OrderID: "o1", Steps: userQuestionSteps("where is my order?"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	calls := extractCalls(interaction)
	if len(calls) != 1 || calls[0].Name != toolGetOrder || calls[0].ID != "c1" {
		t.Fatalf("calls = %+v, want one get_order call", calls)
	}
	if calls[0].Args["order_id"] != "o1" {
		t.Errorf("call args = %v, want the order id", calls[0].Args)
	}
	if interaction.OutputText != nil {
		t.Errorf("a tool-call turn should not read as a final answer: %q", *interaction.OutputText)
	}
}

// The production failure replayed at the wire: a turn that pairs the
// signed thought step with a namespaced call must go back exactly as
// received, or the next round is invalid_request.
func TestGeminiModelRoundTripsThoughtSignatures(t *testing.T) {
	fake := &fakeGemini{bodies: []string{fmt.Sprintf(
		`{"id":"i1","status":"requires_action","steps":[%s,%s]}`,
		thoughtStep("sig-1"),
		callStep("c1", "default_api:"+toolGetOrder, `{"order_id":"o1"}`)),
	}}
	model := newGeminiOverFake(t, fake)
	first, err := model.Create(context.Background(), RoundInput{
		OrderID: "o1", Steps: userQuestionSteps("where is my order?"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// the tool loop's replay: the model's own steps ride along verbatim
	steps := append(userQuestionSteps("where is my order?"), modelSteps(first)...)
	if _, err := model.Create(context.Background(), RoundInput{
		OrderID: "o1", Steps: steps,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(fake.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(fake.requests))
	}
	input, _ := fake.requests[1]["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input steps = %d, want the question, the thought and the call", len(input))
	}
	thought, _ := input[1].(map[string]any)
	if thought["type"] != "thought" || thought["signature"] != "sig-1" {
		t.Fatalf("the replayed thought step lost its signature: %v", thought)
	}
	call, _ := input[2].(map[string]any)
	if call["type"] != "function_call" || call["name"] != "default_api:get_order" {
		t.Fatalf("the echoed call changed the model's own form: %v", call)
	}
}
