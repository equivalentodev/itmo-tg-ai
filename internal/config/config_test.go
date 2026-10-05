package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func valid() map[string]string {
	return map[string]string{
		"BOT_TOKEN":         "123456:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"POSTGRES_PASSWORD": "db-secret",
		"LLM_BASE_URL":      "https://llm.example/v1/",
		"LLM_API_KEY":       "sk-example",
		"LLM_MODEL":         "model-x",
	}
}

func TestParseDefaults(t *testing.T) {
	c, err := Parse(valid())

	if err != nil {
		t.Fatal(err)
	}
	if c.LLMBaseURL != "https://llm.example/v1" || c.LLMTimeout != 60*time.Second ||
		c.HistoryMaxMessages != 20 || c.HistoryMaxChars != 16000 || c.PostgresPort != 5432 {
		t.Errorf("config = %+v", c)
	}
}

func TestParseRejectsMissingOrInvalidValues(t *testing.T) {
	tests := []struct{ key, value, wantPrefix string }{
		{"LLM_API_KEY", "", "LLM_API_KEY:"},
		{"LLM_MODEL", "", "LLM_MODEL:"},
		{"LLM_BASE_URL", "", "LLM_BASE_URL:"},
		{"LLM_BASE_URL", "https://user:pass@llm.example/v1", "LLM_BASE_URL:"},
		{"BOT_TOKEN", "not-a-token", "BOT_TOKEN:"},
		{"POSTGRES_PASSWORD", "", "POSTGRES_PASSWORD:"},
		{"HISTORY_MAX_MESSAGES", "-1", "HISTORY_MAX_MESSAGES:"},
		{"HISTORY_MAX_CHARS", "abc", "HISTORY_MAX_CHARS:"},
		{"LLM_PROXY_URL", "ftp://secret@proxy:1", "LLM_PROXY_URL:"},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			v := valid()
			v[tt.key] = tt.value

			_, err := Parse(v)

			var cfgErr *Error
			if !errors.As(err, &cfgErr) || !strings.HasPrefix(err.Error(), tt.wantPrefix) {
				t.Fatalf("err = %v", err)
			}
			if tt.value != "" && strings.Contains(err.Error(), tt.value) {
				t.Error("сообщение об ошибке содержит значение настройки")
			}
		})
	}
}

func TestSecretsIncludeProxyPassword(t *testing.T) {
	v := valid()
	v["LLM_PROXY_URL"] = "http://user:p%40ss@proxy.example:3128"

	c, err := Parse(v)

	if err != nil {
		t.Fatal(err)
	}
	secrets := strings.Join(c.Secrets(), "\n")
	for _, s := range []string{"sk-example", "db-secret", c.BotToken, "p@ss"} {
		if !strings.Contains(secrets, s) {
			t.Errorf("Secrets() не содержит %q", s)
		}
	}
}
