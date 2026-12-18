package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/anthropics/anthropic-sdk-go/v2/shared"
)

const (
	defaultAnthropicBaseURL   = "https://api.anthropic.com"
	defaultAnthropicMaxTokens = 16384
	minThinkingBudgetTokens   = 1024
)

// AnthropicClient speaks the Anthropic Messages API via the official Go SDK,
// using SSE streaming, tool calling, adaptive/extended thinking, and prompt caching.
type AnthropicClient struct {
	client    anthropic.Client
	model     string
	effort    string
	maxTokens int64
	backoff   time.Duration
}

// anthropicThinkingBlock is the wire representation stored inside
// ChatMessage.ReasoningContent so thinking (with signature) and
// redacted_thinking blocks are echoed back unmodified across turns.
type anthropicThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

func NewAnthropicClient(cfg LLMConfig, extraOpts ...option.RequestOption) *AnthropicClient {
	opts := []option.RequestOption{
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(cfg.Key),
		option.WithMaxRetries(llmAttempts - 1),
		option.WithRequestTimeout(llmTimeout),
		option.WithStreamIdleTimeout(llmTimeout),
	}
	if base := normalizeAnthropicBaseURL(cfg.BaseURL); base != "" {
		opts = append(opts, option.WithBaseURL(base))
	}
	opts = append(opts, extraOpts...)

	maxTokens := int64(cfg.MaxTokens)
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	return &AnthropicClient{
		client:    anthropic.NewClient(opts...),
		model:     cfg.Model,
		effort:    cfg.Effort,
		maxTokens: maxTokens,
		backoff:   llmBackoff,
	}
}

func (c *AnthropicClient) Chat(ctx context.Context, msgs []ChatMessage, tools []ToolDef) (msg ChatMessage, usage Usage, err error) {
	params := c.buildParams(msgs, tools)
	err = retry(ctx, c.backoff, func() (again bool, err error) {
		msg, usage, again, err = c.do(ctx, params)
		return again, err
	})
	return msg, usage, err
}

func (c *AnthropicClient) do(ctx context.Context, params anthropic.MessageNewParams) (msg ChatMessage, usage Usage, again bool, err error) {
	stream := c.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	if err := stream.Err(); err != nil {
		// HTTP and connection errors have already been retried by the SDK.
		return msg, usage, false, fmt.Errorf("llm request: %w", err)
	}

	var acc anthropic.Message
	stopped := false
	for stream.Next() {
		ev := stream.Current()
		if err := acc.Accumulate(ev); err != nil {
			return msg, usage, true, fmt.Errorf("llm stream: %w", err)
		}
		if ev.Type == "message_stop" {
			stopped = true
		}
	}
	if err := stream.Err(); err != nil {
		return msg, usage, isRetryableStreamError(ctx, err), fmt.Errorf("llm stream: %w", err)
	}
	if !stopped {
		return msg, usage, ctx.Err() == nil, errors.New("llm stream: ended before message_stop")
	}
	return decodeAnthropicMessage(&acc)
}

func (c *AnthropicClient) buildParams(msgs []ChatMessage, tools []ToolDef) anthropic.MessageNewParams {
	params := anthropic.MessageNewParams{
		Model:        anthropic.Model(c.model),
		MaxTokens:    c.maxTokens,
		CacheControl: anthropic.NewCacheControlEphemeralParam(),
	}
	applyAnthropicEffort(&params, c.model, c.effort, c.maxTokens)

	for _, t := range tools {
		var schema anthropic.ToolInputSchemaParam
		if len(t.Function.Parameters) > 0 {
			schema = param.Override[anthropic.ToolInputSchemaParam](t.Function.Parameters)
		}
		tp := anthropic.ToolParam{
			Name:        t.Function.Name,
			InputSchema: schema,
		}
		if t.Function.Description != "" {
			tp.Description = anthropic.String(t.Function.Description)
		}
		params.Tools = append(params.Tools, anthropic.ToolUnionParam{OfTool: &tp})
	}

	var (
		system []anthropic.TextBlockParam
		out    []anthropic.MessageParam
	)
	appendUser := func(blocks ...anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].OfUser != nil {
			out[n-1].OfUser.Content = append(out[n-1].OfUser.Content, blocks...)
			return
		}
		out = append(out, anthropic.NewUserMessage(blocks...))
	}
	appendAssistant := func(blocks ...anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].OfAssistant != nil {
			out[n-1].OfAssistant.Content = append(out[n-1].OfAssistant.Content, blocks...)
			return
		}
		out = append(out, anthropic.NewAssistantMessage(blocks...))
	}

	for _, m := range msgs {
		switch m.Role {
		case "system":
			if m.Content != "" {
				system = append(system, anthropic.TextBlockParam{Text: m.Content})
			}
		case "user":
			if m.Content != "" {
				appendUser(anthropic.NewTextBlock(m.Content))
			}
		case "tool":
			if m.Content == "" {
				appendUser(anthropic.ContentBlockParamUnion{
					OfToolResult: &anthropic.ToolResultBlockParam{ToolUseID: m.ToolCallID},
				})
			} else {
				appendUser(anthropic.NewToolResultBlock(m.ToolCallID, m.Content, false))
			}
		case "assistant":
			var blocks []anthropic.ContentBlockParamUnion
			blocks = append(blocks, parseAnthropicThinking(m.ReasoningContent)...)
			if m.Content != "" {
				blocks = append(blocks, anthropic.NewTextBlock(m.Content))
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, anthropic.NewToolUseBlock(tc.ID, toolInputJSON(tc.Function.Arguments), tc.Function.Name))
			}
			appendAssistant(blocks...)
		}
	}

	if len(system) > 0 {
		// Pin tools + system so history trims and idle resets keep hitting the static prefix,
		// while top-level cache_control slides automatically with the conversation tail.
		system[len(system)-1].CacheControl = anthropic.NewCacheControlEphemeralParam()
		params.System = system
	}
	params.Messages = out
	return params
}

func decodeAnthropicMessage(acc *anthropic.Message) (msg ChatMessage, usage Usage, again bool, err error) {
	switch acc.StopReason {
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return msg, usage, false, fmt.Errorf("llm response incomplete: %s", acc.StopReason)
	case anthropic.StopReasonRefusal:
		if acc.StopDetails.Explanation != "" {
			return msg, usage, false, fmt.Errorf("llm refused (%s): %s", acc.StopDetails.Category, acc.StopDetails.Explanation)
		}
		return msg, usage, false, errors.New("llm refused response")
	}

	var (
		text     strings.Builder
		thinking []anthropicThinkingBlock
	)
	msg.Role = "assistant"
	for _, block := range acc.Content {
		switch b := block.AsAny().(type) {
		case anthropic.TextBlock:
			text.WriteString(b.Text)
		case anthropic.ThinkingBlock:
			if b.Signature != "" {
				thinking = append(thinking, anthropicThinkingBlock{
					Type:      "thinking",
					Thinking:  b.Thinking,
					Signature: b.Signature,
				})
			}
		case anthropic.RedactedThinkingBlock:
			if b.Data != "" {
				thinking = append(thinking, anthropicThinkingBlock{
					Type: "redacted_thinking",
					Data: b.Data,
				})
			}
		case anthropic.ToolUseBlock:
			id := b.ID
			if id == "" {
				id = "toolu_" + strconv.Itoa(len(msg.ToolCalls))
			}
			args := strings.TrimSpace(string(b.Input))
			if args == "" {
				args = "{}"
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   id,
				Type: "function",
				Function: FunctionCall{
					Name:      b.Name,
					Arguments: args,
				},
			})
		}
	}
	msg.Content = text.String()
	if len(thinking) > 0 {
		raw, _ := json.Marshal(thinking)
		msg.ReasoningContent = string(raw)
	}
	// Anthropic reports input_tokens exclusive of cached tokens; the total
	// prompt size is the sum of uncached, cache-creation, and cache-read tokens.
	usage = Usage{
		Prompt:     int(acc.Usage.InputTokens + acc.Usage.CacheCreationInputTokens + acc.Usage.CacheReadInputTokens),
		Cached:     int(acc.Usage.CacheReadInputTokens),
		Completion: int(acc.Usage.OutputTokens),
	}
	return msg, usage, false, nil
}

func applyAnthropicEffort(params *anthropic.MessageNewParams, model, effort string, maxTokens int64) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		return
	}
	if effort == "none" || effort == "disabled" || effort == "off" {
		disabled := anthropic.NewThinkingConfigDisabledParam()
		params.Thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &disabled}
		return
	}
	if isLegacyThinkingModel(model) {
		if budget := legacyThinkingBudget(effort, maxTokens); budget >= minThinkingBudgetTokens {
			params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
		}
		return
	}
	if effort == "minimal" {
		effort = string(anthropic.OutputConfigEffortLow)
	}
	params.Thinking = anthropic.ThinkingConfigParamUnion{
		OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{},
	}
	params.OutputConfig = anthropic.OutputConfigParam{
		Effort: anthropic.OutputConfigEffort(effort),
	}
}

// isLegacyThinkingModel reports whether model uses manual budget_tokens
// extended thinking (Claude 3.7 through 4.5) rather than adaptive thinking
// paired with output_config.effort (Claude 4.6+, 5.x, and newer).
func isLegacyThinkingModel(model string) bool {
	m := strings.ToLower(model)
	for _, p := range []string{
		"claude-3-7-",
		"claude-3.7-",
		"claude-opus-4-0",
		"claude-opus-4-1",
		"claude-opus-4-5",
		"claude-opus-4-2025",
		"claude-sonnet-4-0",
		"claude-sonnet-4-5",
		"claude-sonnet-4-2025",
		"claude-haiku-4-5",
		"claude-4-opus",
		"claude-4-sonnet",
	} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

func legacyThinkingBudget(effort string, maxTokens int64) int64 {
	if maxTokens <= minThinkingBudgetTokens {
		return 0
	}
	var budget int64
	switch effort {
	case "minimal", "low":
		budget = 2048
	case "medium":
		budget = 4096
	case "high":
		budget = 8192
	case "xhigh", "max":
		budget = 12288
	default:
		budget = 4096
	}
	if budget >= maxTokens {
		budget = maxTokens - 1
	}
	return budget
}

func parseAnthropicThinking(raw string) []anthropic.ContentBlockParamUnion {
	if raw == "" {
		return nil
	}
	var blocks []anthropicThinkingBlock
	if json.Unmarshal([]byte(raw), &blocks) != nil {
		return nil
	}
	out := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "thinking":
			if b.Signature != "" {
				out = append(out, anthropic.NewThinkingBlock(b.Signature, b.Thinking))
			}
		case "redacted_thinking":
			if b.Data != "" {
				out = append(out, anthropic.NewRedactedThinkingBlock(b.Data))
			}
		}
	}
	return out
}

func toolInputJSON(args string) json.RawMessage {
	trimmed := strings.TrimSpace(args)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	return json.RawMessage(`{}`)
}

func normalizeAnthropicBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	base = strings.TrimSuffix(base, "/v1")
	if base == "" || base == defaultAnthropicBaseURL {
		return ""
	}
	return base
}

func isRetryableStreamError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Type() {
		case shared.ErrorTypeOverloadedError,
			shared.ErrorTypeAPIError,
			shared.ErrorTypeRateLimitError,
			shared.ErrorTypeTimeoutError,
			shared.ErrorTypeConflictError:
			return true
		default:
			return false
		}
	}
	return true
}
