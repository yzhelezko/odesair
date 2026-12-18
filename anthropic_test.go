package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

func testAnthropic(t *testing.T, model, effort string, maxTokens int, h http.HandlerFunc) *AnthropicClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewAnthropicClient(LLMConfig{
		API:       llmAPIAnthropic,
		BaseURL:   srv.URL,
		Model:     model,
		Key:       "sk-ant-secret",
		Effort:    effort,
		MaxTokens: maxTokens,
	}, option.WithHTTPClient(srv.Client()))
	c.backoff = time.Millisecond
	return c
}

func anthropicSSE(w http.ResponseWriter, events ...[2]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, ev := range events {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev[0], ev[1])
	}
}

func okAnthropicStream(w http.ResponseWriter, text string) {
	anthropicSSE(w,
		[2]string{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":900,"output_tokens":1}}}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text)},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":12}}`},
		[2]string{"message_stop", `{"type":"message_stop"}`},
	)
}

func TestAnthropicRequestShape(t *testing.T) {
	var (
		path   string
		header http.Header
		body   map[string]any
	)
	c := testAnthropic(t, "claude-sonnet-4-6", "medium", 8192, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		header = r.Header.Clone()
		json.NewDecoder(r.Body).Decode(&body)
		okAnthropicStream(w, "ok")
	})

	msgs := []ChatMessage{
		{Role: "system", Content: "RULES"},
		{Role: "user", Content: "first"},
		{
			Role: "assistant", Content: "checking",
			ReasoningContent: `[{"type":"thinking","thinking":"step 1","signature":"sig1"},{"type":"thinking","signature":"sig-omitted"},{"type":"redacted_thinking","data":"ENC_DATA"}]`,
			ToolCalls: []ToolCall{
				{ID: "toolu_1", Type: "function", Function: FunctionCall{Name: toolSendAlert, Arguments: `{"danger":true,"reason":"r5","text":"alarm"}`}},
				{ID: "toolu_2", Type: "function", Function: FunctionCall{Name: toolGetRecent, Arguments: `{"channel":"src"}`}},
			},
		},
		{Role: "tool", ToolCallID: "toolu_1", Content: "Отправлено."},
		{Role: "tool", ToolCallID: "toolu_2", Content: ""},
		{Role: "user", Content: "second"},
		{Role: "assistant", Content: "plain", ReasoningContent: `[{"type":"reasoning","encrypted_content":"openai"}]`},
		{Role: "user", Content: "third"},
	}
	if _, _, err := c.Chat(context.Background(), msgs, toolDefs([]string{"src"})); err != nil {
		t.Fatal(err)
	}

	if path != "/v1/messages" {
		t.Fatalf("path = %q, want /v1/messages", path)
	}
	if header.Get("Authorization") != "Bearer sk-ant-secret" || header.Get("Anthropic-Version") == "" {
		t.Fatalf("headers = %v", header)
	}
	if body["model"] != "claude-sonnet-4-6" || body["max_tokens"] != float64(8192) || body["stream"] != true {
		t.Fatalf("top-level body = %v", body)
	}
	if cc, _ := body["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("top-level cache_control = %v", body["cache_control"])
	}
	if th, _ := body["thinking"].(map[string]any); th["type"] != "adaptive" {
		t.Fatalf("thinking = %v", body["thinking"])
	}
	if oc, _ := body["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Fatalf("output_config = %v", body["output_config"])
	}

	sysBlocks := body["system"].([]any)
	if len(sysBlocks) != 1 {
		t.Fatalf("system = %v", sysBlocks)
	}
	sys0 := sysBlocks[0].(map[string]any)
	if sys0["text"] != "RULES" || sys0["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("system[0] = %v", sys0)
	}

	tools := body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", tools)
	}
	tool0 := tools[0].(map[string]any)
	schema0 := tool0["input_schema"].(map[string]any)
	if tool0["name"] != toolSendAlert || tool0["description"] == "" || schema0["type"] != "object" || schema0["properties"] == nil {
		t.Fatalf("tool[0] = %v", tool0)
	}

	gotMsgs := body["messages"].([]any)
	if len(gotMsgs) != 5 {
		t.Fatalf("messages len = %d, want 5 (strict alternation with merged tool_results + user): %v", len(gotMsgs), gotMsgs)
	}
	wantRoles := []string{"user", "assistant", "user", "assistant", "user"}
	for i, wantRole := range wantRoles {
		if got := gotMsgs[i].(map[string]any)["role"]; got != wantRole {
			t.Fatalf("messages[%d].role = %v, want %s", i, got, wantRole)
		}
	}

	// Verify assistant[1] preserves thinking (including omitted thinking=""), redacted_thinking, text, tool_use in order.
	a1 := gotMsgs[1].(map[string]any)["content"].([]any)
	var a1Types []string
	for _, raw := range a1 {
		a1Types = append(a1Types, raw.(map[string]any)["type"].(string))
	}
	if got := strings.Join(a1Types, ","); got != "thinking,thinking,redacted_thinking,text,tool_use,tool_use" {
		t.Fatalf("assistant[1] block types = %s", got)
	}
	omitted := a1[1].(map[string]any)
	if omitted["thinking"] != "" || omitted["signature"] != "sig-omitted" {
		t.Fatalf("omitted thinking block = %v", omitted)
	}
	redacted := a1[2].(map[string]any)
	if redacted["data"] != "ENC_DATA" {
		t.Fatalf("redacted thinking block = %v", redacted)
	}
	tu := a1[4].(map[string]any)
	if tu["id"] != "toolu_1" || tu["name"] != toolSendAlert || tu["input"].(map[string]any)["danger"] != true {
		t.Fatalf("tool_use block = %v", tu)
	}

	// Verify user[2] merges both tool_results before the next user text, and omits empty tool_result content.
	u2 := gotMsgs[2].(map[string]any)["content"].([]any)
	if len(u2) != 3 {
		t.Fatalf("user[2] blocks = %v", u2)
	}
	if u2[0].(map[string]any)["type"] != "tool_result" || u2[0].(map[string]any)["tool_use_id"] != "toolu_1" {
		t.Fatalf("user[2][0] = %v", u2[0])
	}
	if u2[1].(map[string]any)["type"] != "tool_result" || u2[1].(map[string]any)["tool_use_id"] != "toolu_2" {
		t.Fatalf("user[2][1] = %v", u2[1])
	}
	if _, hasContent := u2[1].(map[string]any)["content"]; hasContent {
		t.Fatalf("empty tool_result must omit content: %v", u2[1])
	}
	if u2[2].(map[string]any)["type"] != "text" || u2[2].(map[string]any)["text"] != "second" {
		t.Fatalf("user[2][2] = %v", u2[2])
	}

	// Foreign reasoning format on assistant[3] must be ignored cleanly.
	a3 := gotMsgs[3].(map[string]any)["content"].([]any)
	if len(a3) != 1 || a3[0].(map[string]any)["type"] != "text" {
		t.Fatalf("assistant[3] = %v", a3)
	}
}

func TestAnthropicEffortModes(t *testing.T) {
	cases := []struct {
		name         string
		model        string
		effort       string
		maxTokens    int
		wantThinking map[string]any
		wantEffort   string
	}{
		{"modern adaptive high", "claude-opus-5-5", "high", 16384, map[string]any{"type": "adaptive"}, "high"},
		{"modern adaptive xhigh", "claude-sonnet-4-6", "xhigh", 16384, map[string]any{"type": "adaptive"}, "xhigh"},
		{"modern minimal maps to low", "claude-haiku-5-5", "minimal", 16384, map[string]any{"type": "adaptive"}, "low"},
		{"modern disabled", "claude-sonnet-4-6", "none", 16384, map[string]any{"type": "disabled"}, ""},
		{"modern empty omits both", "claude-sonnet-4-6", "", 16384, nil, ""},
		{"legacy haiku 4.5 medium", "claude-haiku-4-5", "medium", 16384, map[string]any{"type": "enabled", "budget_tokens": float64(4096)}, ""},
		{"legacy sonnet 4.5 low", "claude-sonnet-4-5-20250929", "low", 16384, map[string]any{"type": "enabled", "budget_tokens": float64(2048)}, ""},
		{"legacy opus 4.5 clamped budget", "claude-opus-4-5", "max", 8192, map[string]any{"type": "enabled", "budget_tokens": float64(8191)}, ""},
		{"legacy disabled", "claude-haiku-4-5", "disabled", 16384, map[string]any{"type": "disabled"}, ""},
		{"legacy tiny max_tokens skips enabled", "claude-haiku-4-5", "low", 1024, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			c := testAnthropic(t, tc.model, tc.effort, tc.maxTokens, func(w http.ResponseWriter, r *http.Request) {
				json.NewDecoder(r.Body).Decode(&body)
				okAnthropicStream(w, "ok")
			})
			if _, _, err := c.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, nil); err != nil {
				t.Fatal(err)
			}
			if tc.wantThinking == nil {
				if _, ok := body["thinking"]; ok {
					t.Fatalf("thinking must be omitted: %#v", body["thinking"])
				}
			} else if !reflect.DeepEqual(body["thinking"], tc.wantThinking) {
				t.Fatalf("thinking = %#v, want %#v", body["thinking"], tc.wantThinking)
			}
			if tc.wantEffort == "" {
				if _, ok := body["output_config"]; ok {
					t.Fatalf("output_config must be omitted: %#v", body["output_config"])
				}
			} else if got := body["output_config"].(map[string]any)["effort"]; got != tc.wantEffort {
				t.Fatalf("output_config.effort = %v, want %q", got, tc.wantEffort)
			}
		})
	}
}

func TestAnthropicStreamParsing(t *testing.T) {
	c := testAnthropic(t, "claude-sonnet-4-6", "medium", 16384, func(w http.ResponseWriter, _ *http.Request) {
		anthropicSSE(w,
			[2]string{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":50,"cache_creation_input_tokens":200,"cache_read_input_tokens":1000,"output_tokens":5}}}`},
			[2]string{"ping", `{"type":"ping"}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"проверяю "}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"угрозу"}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part_1"}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"_part_2"}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"OPAQUE_BLOB"}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Угроза "}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Аркадии."}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":2}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_9","name":"send_alert","input":{}}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"danger\":"}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"true}"}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":3}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_10","name":"noop","input":{}}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":4}`},
			[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":95}}`},
			[2]string{"message_stop", `{"type":"message_stop"}`},
		)
	})

	msg, usage, err := c.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "x"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Role != "assistant" || msg.Content != "Угроза Аркадии." || len(msg.ToolCalls) != 2 {
		t.Fatalf("msg = %+v", msg)
	}
	if tc := msg.ToolCalls[0]; tc.ID != "toolu_9" || tc.Type != "function" || tc.Function.Name != "send_alert" || tc.Function.Arguments != `{"danger":true}` {
		t.Fatalf("tool call 0 = %+v", tc)
	}
	if tc := msg.ToolCalls[1]; tc.ID != "toolu_10" || tc.Function.Arguments != `{}` {
		t.Fatalf("tool call 1 = %+v", tc)
	}
	wantReasoning := `[{"type":"thinking","thinking":"проверяю угрозу","signature":"sig_part_1_part_2"},{"type":"redacted_thinking","data":"OPAQUE_BLOB"}]`
	if msg.ReasoningContent != wantReasoning {
		t.Fatalf("reasoning = %s\nwant      %s", msg.ReasoningContent, wantReasoning)
	}
	if usage != (Usage{Prompt: 1250, Cached: 1000, Completion: 95}) {
		t.Fatalf("usage = %+v, want Prompt=1250 Cached=1000 Completion=95", usage)
	}
}

func TestAnthropicErrorsAndRetries(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		events    [][2]string
		wantCalls int32
	}{
		{"http 529 overloaded", 529, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`, nil, llmAttempts},
		{"http 429 rate limit", http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`, nil, llmAttempts},
		{"http 500 server error", http.StatusInternalServerError, `{"type":"error","error":{"type":"api_error","message":"oops"}}`, nil, llmAttempts},
		{"http 400 bad request", http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`, nil, 1},
		{"http 401 unauthorized", http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"key"}}`, nil, 1},
		{
			name:   "mid-stream overloaded",
			status: http.StatusOK,
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`},
			},
			wantCalls: llmAttempts,
		},
		{
			name:   "mid-stream invalid_request",
			status: http.StatusOK,
			events: [][2]string{
				{"error", `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`},
			},
			wantCalls: 1,
		},
		{
			name:   "stream truncated before message_stop",
			status: http.StatusOK,
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
			},
			wantCalls: llmAttempts,
		},
		{
			name:   "stop_reason max_tokens",
			status: http.StatusOK,
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":16384}}`},
				{"message_stop", `{"type":"message_stop"}`},
			},
			wantCalls: 1,
		},
		{
			name:   "stop_reason context window exceeded",
			status: http.StatusOK,
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":1}}`},
				{"message_stop", `{"type":"message_stop"}`},
			},
			wantCalls: 1,
		},
		{
			name:   "stop_reason refusal",
			status: http.StatusOK,
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"general_harms","explanation":"policy"}},"usage":{"output_tokens":1}}`},
				{"message_stop", `{"type":"message_stop"}`},
			},
			wantCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := testAnthropic(t, "claude-sonnet-4-6", "medium", 16384, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.status != http.StatusOK {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After-Ms", "1")
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					return
				}
				anthropicSSE(w, tc.events...)
			})
			if _, _, err := c.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "x"}}, nil); err == nil {
				t.Fatalf("expected error")
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}

	// Recovery on second attempt after a mid-stream overloaded error.
	var calls atomic.Int32
	c := testAnthropic(t, "claude-sonnet-4-6", "medium", 16384, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			anthropicSSE(w, [2]string{"error", `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`})
			return
		}
		okAnthropicStream(w, "recovered")
	})
	msg, _, err := c.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "x"}}, nil)
	if err != nil || msg.Content != "recovered" || calls.Load() != 2 {
		t.Fatalf("recovery: msg = %+v, err = %v, calls = %d", msg, err, calls.Load())
	}
}

func TestAnthropicStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	c := testAnthropic(t, "claude-sonnet-4-6", "medium", 16384, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		cancel()
		anthropicSSE(w, [2]string{"error", `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`})
	})
	c.backoff = time.Hour
	if _, _, err := c.Chat(ctx, []ChatMessage{{Role: "user", Content: "x"}}, nil); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
}

func TestAnthropicMultiTurnAgentCachePrefix(t *testing.T) {
	type capturedReq struct {
		System   json.RawMessage   `json:"system"`
		Tools    json.RawMessage   `json:"tools"`
		Messages []json.RawMessage `json:"messages"`
	}
	var reqs []capturedReq

	c := testAnthropic(t, "claude-sonnet-4-6", "medium", 16384, func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		call := len(reqs)
		reqs = append(reqs, req)

		switch call {
		case 0:
			// Turn 1 round 0: call get_recent_messages (forces a follow-up call).
			anthropicSSE(w,
				[2]string{"message_start", `{"type":"message_start","message":{"id":"m0","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":100,"cache_creation_input_tokens":900,"cache_read_input_tokens":0,"output_tokens":1}}}`},
				[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"need context"}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig0"}}`},
				[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_r0","name":"get_recent_messages","input":{}}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"channel\":\"src\"}"}}`},
				[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`},
				[2]string{"message_stop", `{"type":"message_stop"}`},
			)
		case 1:
			// Turn 1 round 1: call send_alert (ends Turn 1 without a follow-up call).
			anthropicSSE(w,
				[2]string{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"cache_creation_input_tokens":150,"cache_read_input_tokens":1000,"output_tokens":1}}}`},
				[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig1"}}`},
				[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_s1","name":"send_alert","input":{}}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"reason\":\"правило 5\",\"danger\":true,\"text\":\"Шахед на Аркадию\"}"}}`},
				[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`},
				[2]string{"message_stop", `{"type":"message_stop"}`},
			)
		default:
			// Turn 2 & Turn 3: text only.
			okAnthropicStream(w, "повтор")
		}
	})

	tg := &fakeMessenger{posts: []Post{post(1, "история канала")}}
	a := newTestAgent(c, tg)
	if !a.runTurn(context.Background(), []Post{post(2, "шахед на Аркадию")}) {
		t.Fatal("turn 1 failed")
	}
	if !a.runTurn(context.Background(), []Post{post(3, "повтор про шахед")}) {
		t.Fatal("turn 2 failed")
	}
	if !a.runTurn(context.Background(), []Post{post(4, "ещё пост")}) {
		t.Fatal("turn 3 failed")
	}

	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if len(tg.sent) != 1 || tg.sent[0] != "🚨 Шахед на Аркадию" {
		t.Fatalf("sent = %q", tg.sent)
	}
	for i := 1; i < len(reqs); i++ {
		prev, cur := reqs[i-1], reqs[i]
		if string(prev.System) != string(cur.System) {
			t.Fatalf("request %d system diverged from request %d", i, i-1)
		}
		if string(prev.Tools) != string(cur.Tools) {
			t.Fatalf("request %d tools diverged from request %d", i, i-1)
		}
		if len(cur.Messages) <= len(prev.Messages) {
			t.Fatalf("request %d messages len = %d, prev = %d", i, len(cur.Messages), len(prev.Messages))
		}
		for j := range prev.Messages {
			if string(prev.Messages[j]) != string(cur.Messages[j]) {
				t.Fatalf("request %d message[%d] broke cache prefix:\nprev: %s\ncur:  %s", i, j, prev.Messages[j], cur.Messages[j])
			}
		}
	}
}

func TestNormalizeAnthropicBaseURL(t *testing.T) {
	cases := map[string]string{
		"":                                      "",
		"https://api.anthropic.com":             "",
		"https://api.anthropic.com/":            "",
		"https://api.anthropic.com/v1":          "",
		"https://api.anthropic.com/v1/":         "",
		"https://proxy.example.com":             "https://proxy.example.com",
		"https://proxy.example.com/v1":          "https://proxy.example.com",
		"https://proxy.example.com/anthropic/v1/": "https://proxy.example.com/anthropic",
		"https://proxy.example.com/myv1":        "https://proxy.example.com/myv1",
	}
	for in, want := range cases {
		if got := normalizeAnthropicBaseURL(in); got != want {
			t.Errorf("normalizeAnthropicBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}
