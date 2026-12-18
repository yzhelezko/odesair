package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	sessionPath = "config/tdlib-session"
	promptPath  = "config/system_message.txt"
	sirenURL    = "https://siren.pp.ua/api/v3/alerts/964"
	timezone    = "Europe/Kyiv"

	defaultLLMBaseURL    = "https://api.z.ai/api/coding/paas/v4"
	defaultLLMModel      = "glm-5.3"
	defaultLLMEffort     = "medium"
	defaultAuthFile      = "config/openai-auth.json"
	openaiModelPrefix    = "openai/"
	anthropicModelPrefix = "anthropic/"
	minContextTokens     = 4000

	llmAPIChat      = "chat"
	llmAPIOpenAI    = "openai"
	llmAPIAnthropic = "anthropic"
)

type LLMConfig struct {
	// API selects the wire protocol: "chat" (OpenAI chat completions),
	// "openai" (ChatGPT sign-in + Responses API), or "anthropic" (Messages API).
	API           string
	BaseURL       string
	Model         string
	Key           string
	Effort        string
	MaxTokens     int
	AuthFile      string
	AuthSecret    string
	ContextTokens int
}

type Config struct {
	AppID    int
	AppHash  string
	Phone    string
	Password string

	Sources     []string
	OutChannel  string
	SendEnabled bool

	LLM LLMConfig

	AlertGrace time.Duration
}

func loadLLMConfig() (LLMConfig, error) {
	var errs []error
	cfg := LLMConfig{
		API:        strings.ToLower(getEnv("LLM_API", "")),
		BaseURL:    defaultLLMBaseURL,
		Model:      getEnv("LLM_MODEL", defaultLLMModel),
		Key:        getEnv("API_KEY", ""),
		Effort:     getEnv("LLM_EFFORT", defaultLLMEffort),
		AuthFile:   getEnv("OPENAI_AUTH_FILE", defaultAuthFile),
		AuthSecret: getEnv("OPENAI_AUTH_SECRET", ""),
	}
	// With a custom endpoint and unset LLM_API, openai/<id> or anthropic/<id>
	// is that endpoint's own model id (OpenRouter).
	base, custom := os.LookupEnv("LLM_BASE_URL")
	if custom {
		cfg.BaseURL = strings.TrimRight(strings.TrimSpace(base), "/")
	}

	switch cfg.API {
	case "":
		switch {
		case !custom && strings.HasPrefix(cfg.Model, openaiModelPrefix):
			cfg.API = llmAPIOpenAI
			cfg.Model = strings.TrimPrefix(cfg.Model, openaiModelPrefix)
			cfg.BaseURL = openaiResponsesURL
		case !custom && strings.HasPrefix(cfg.Model, anthropicModelPrefix):
			cfg.API = llmAPIAnthropic
			cfg.Model = strings.TrimPrefix(cfg.Model, anthropicModelPrefix)
			cfg.BaseURL = defaultAnthropicBaseURL
		default:
			cfg.API = llmAPIChat
		}
	case llmAPIChat:
	case llmAPIOpenAI:
		cfg.Model = strings.TrimPrefix(cfg.Model, openaiModelPrefix)
		cfg.BaseURL = openaiResponsesURL
	case llmAPIAnthropic:
		cfg.Model = strings.TrimPrefix(cfg.Model, anthropicModelPrefix)
		if !custom {
			cfg.BaseURL = defaultAnthropicBaseURL
		}
	default:
		errs = append(errs, fmt.Errorf("LLM_API must be one of %s, %s, %s", llmAPIChat, llmAPIOpenAI, llmAPIAnthropic))
	}

	if cfg.Model == "" {
		errs = append(errs, errors.New("LLM_MODEL is empty"))
	}
	if cfg.API != llmAPIOpenAI && cfg.Key == "" {
		errs = append(errs, errors.New("API_KEY is required"))
	}
	if cfg.API != llmAPIOpenAI && cfg.BaseURL == "" {
		errs = append(errs, errors.New("LLM_BASE_URL is empty"))
	}

	if raw, ok := os.LookupEnv("LLM_MAX_TOKENS"); ok {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || v <= 0 {
			errs = append(errs, errors.New("LLM_MAX_TOKENS must be a positive integer"))
		} else {
			cfg.MaxTokens = v
		}
	}

	var err error
	if cfg.ContextTokens, err = strconv.Atoi(getEnv("LLM_CONTEXT_TOKENS", "32000")); err != nil || cfg.ContextTokens < minContextTokens {
		errs = append(errs, fmt.Errorf("LLM_CONTEXT_TOKENS must be an integer >= %d", minContextTokens))
	}
	return cfg, errors.Join(errs...)
}

func loadConfig() (Config, error) {
	var errs []error
	required := func(key string) string {
		v := getEnv(key, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", key))
		}
		return v
	}
	boolean := func(key string, fallback bool) bool {
		v, err := strconv.ParseBool(getEnv(key, strconv.FormatBool(fallback)))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		return v
	}

	cfg := Config{
		AppHash:     required("APPHASH"),
		Phone:       required("PHONE_NUMBER"),
		Password:    getEnv("TG_PASSWORD", ""),
		Sources:     splitList(getEnv("SOURCE_CHANNELS", "xydessa_live,freechat_odesa,odesairxydessa,Sila_GO")),
		OutChannel:  getEnv("SEND_TO_CHANNEL", "odesair"),
		SendEnabled: boolean("ENABLE_TELEGRAM_SEND", true),
	}

	var err error
	if cfg.LLM, err = loadLLMConfig(); err != nil {
		errs = append(errs, err)
	}
	if cfg.AppID, err = strconv.Atoi(required("APPID")); err != nil {
		errs = append(errs, fmt.Errorf("APPID: %w", err))
	}
	if cfg.AlertGrace, err = time.ParseDuration(getEnv("ALERT_GRACE", "10m")); err != nil {
		errs = append(errs, fmt.Errorf("ALERT_GRACE: %w", err))
	}
	if len(cfg.Sources) == 0 {
		errs = append(errs, errors.New("SOURCE_CHANNELS is empty"))
	}
	return cfg, errors.Join(errs...)
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(v)
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimPrefix(strings.TrimSpace(p), "@"); p != "" {
			out = append(out, p)
		}
	}
	return out
}
