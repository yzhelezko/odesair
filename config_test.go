package main

import (
	"os"
	"testing"
)

func clearLLMEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"LLM_API", "LLM_BASE_URL", "LLM_MODEL", "API_KEY",
		"LLM_EFFORT", "LLM_MAX_TOKENS", "LLM_CONTEXT_TOKENS",
		"OPENAI_AUTH_FILE", "OPENAI_AUTH_SECRET",
	} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

func TestLoadLLMConfig(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		wantAPI   string
		wantBase  string
		wantModel string
		wantMax   int
		wantErr   bool
	}{
		{
			name:      "default chat completions",
			env:       map[string]string{"API_KEY": "k"},
			wantAPI:   llmAPIChat,
			wantBase:  defaultLLMBaseURL,
			wantModel: defaultLLMModel,
		},
		{
			name:      "openai prefix selects ChatGPT Responses API without API_KEY",
			env:       map[string]string{"LLM_MODEL": "openai/gpt-5.4"},
			wantAPI:   llmAPIOpenAI,
			wantBase:  openaiResponsesURL,
			wantModel: "gpt-5.4",
		},
		{
			name:      "anthropic prefix without base URL selects direct api.anthropic.com",
			env:       map[string]string{"LLM_MODEL": "anthropic/claude-sonnet-4-6", "API_KEY": "sk-ant"},
			wantAPI:   llmAPIAnthropic,
			wantBase:  defaultAnthropicBaseURL,
			wantModel: "claude-sonnet-4-6",
		},
		{
			name:    "anthropic prefix requires API_KEY",
			env:     map[string]string{"LLM_MODEL": "anthropic/claude-sonnet-4-6"},
			wantErr: true,
		},
		{
			name:      "openrouter keeps anthropic prefix on chat completions",
			env:       map[string]string{"LLM_BASE_URL": "https://openrouter.ai/api/v1/", "LLM_MODEL": "anthropic/claude-sonnet-4-6", "API_KEY": "or-key"},
			wantAPI:   llmAPIChat,
			wantBase:  "https://openrouter.ai/api/v1",
			wantModel: "anthropic/claude-sonnet-4-6",
		},
		{
			name:      "openrouter keeps openai prefix on chat completions",
			env:       map[string]string{"LLM_BASE_URL": "https://openrouter.ai/api/v1", "LLM_MODEL": "openai/gpt-5", "API_KEY": "or-key"},
			wantAPI:   llmAPIChat,
			wantBase:  "https://openrouter.ai/api/v1",
			wantModel: "openai/gpt-5",
		},
		{
			name:      "explicit LLM_API=anthropic without base URL",
			env:       map[string]string{"LLM_API": "anthropic", "LLM_MODEL": "claude-opus-5-5", "API_KEY": "sk-ant"},
			wantAPI:   llmAPIAnthropic,
			wantBase:  defaultAnthropicBaseURL,
			wantModel: "claude-opus-5-5",
		},
		{
			name:      "explicit LLM_API=anthropic with custom base URL strips prefix",
			env:       map[string]string{"LLM_API": "ANTHROPIC", "LLM_BASE_URL": "https://proxy.example.com/v1/", "LLM_MODEL": "anthropic/claude-sonnet-4-6", "API_KEY": "k", "LLM_MAX_TOKENS": "8192"},
			wantAPI:   llmAPIAnthropic,
			wantBase:  "https://proxy.example.com/v1",
			wantModel: "claude-sonnet-4-6",
			wantMax:   8192,
		},
		{
			name:      "explicit LLM_API=chat overrides model prefix",
			env:       map[string]string{"LLM_API": "chat", "LLM_MODEL": "anthropic/claude-sonnet-4-6", "API_KEY": "k"},
			wantAPI:   llmAPIChat,
			wantBase:  defaultLLMBaseURL,
			wantModel: "anthropic/claude-sonnet-4-6",
		},
		{
			name:    "unknown LLM_API fails",
			env:     map[string]string{"LLM_API": "bedrock", "API_KEY": "k"},
			wantErr: true,
		},
		{
			name:    "empty model after prefix fails",
			env:     map[string]string{"LLM_MODEL": "anthropic/", "API_KEY": "k"},
			wantErr: true,
		},
		{
			name:    "set-but-empty LLM_BASE_URL fails",
			env:     map[string]string{"LLM_API": "anthropic", "LLM_BASE_URL": "", "LLM_MODEL": "claude-sonnet-4-6", "API_KEY": "k"},
			wantErr: true,
		},
		{
			name:    "invalid LLM_MAX_TOKENS fails",
			env:     map[string]string{"API_KEY": "k", "LLM_MAX_TOKENS": "0"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearLLMEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := loadLLMConfig()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if cfg.API != tc.wantAPI || cfg.BaseURL != tc.wantBase || cfg.Model != tc.wantModel || cfg.MaxTokens != tc.wantMax {
				t.Fatalf("cfg = %+v, want API=%q BaseURL=%q Model=%q MaxTokens=%d",
					cfg, tc.wantAPI, tc.wantBase, tc.wantModel, tc.wantMax)
			}
		})
	}
}

func TestNewLLMRoutesProviders(t *testing.T) {
	if _, ok := newLLM(LLMConfig{API: llmAPIChat, BaseURL: defaultLLMBaseURL, Model: "m", Key: "k"}).(*ChatClient); !ok {
		t.Fatal("chat API must create *ChatClient")
	}
	if _, ok := newLLM(LLMConfig{API: llmAPIOpenAI, Model: "gpt-5.4"}).(*ResponsesClient); !ok {
		t.Fatal("openai API must create *ResponsesClient")
	}
	if _, ok := newLLM(LLMConfig{API: llmAPIAnthropic, BaseURL: defaultAnthropicBaseURL, Model: "claude-sonnet-4-6", Key: "k"}).(*AnthropicClient); !ok {
		t.Fatal("anthropic API must create *AnthropicClient")
	}
}
