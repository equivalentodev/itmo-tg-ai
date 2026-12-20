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

func TestMCPServerEnvExcludesBotSecrets(t *testing.T) {
	// Arrange: в окружении бота есть и секреты Telegram/LLM, и настройки сервера.
	v := valid()
	v["SCHEDULE_FILE"] = "data/other.json"

	// Act
	c, err := Parse(v)

	// Assert: серверу уходит только нужное (принцип наименьших привилегий).
	if err != nil {
		t.Fatal(err)
	}
	if c.MCPServerEnv["SCHEDULE_FILE"] != "data/other.json" || c.MCPServerEnv["POSTGRES_PASSWORD"] != "db-secret" {
		t.Errorf("env сервера: %v", c.MCPServerEnv)
	}
	for _, secret := range []string{"BOT_TOKEN", "LLM_API_KEY", "LLM_BASE_URL"} {
		if _, ok := c.MCPServerEnv[secret]; ok {
			t.Errorf("%s передаётся MCP-серверу", secret)
		}
	}
	if c.MCPServerCommand != "bin/mcp-server" || c.AgentDefaultTimezone != "Europe/Moscow" {
		t.Errorf("значения по умолчанию: %q %q", c.MCPServerCommand, c.AgentDefaultTimezone)
	}
}

func TestParseRejectsBadAgentSettings(t *testing.T) {
	for key, value := range map[string]string{
		"MCP_TRUST_SECRET":       "short",
		"AGENT_DEFAULT_TIMEZONE": "MSK+3",
	} {
		v := valid()
		v[key] = value
		_, err := Parse(v)
		if err == nil || !strings.HasPrefix(err.Error(), key+":") || strings.Contains(err.Error(), value) {
			t.Errorf("%s=%q: %v", key, value, err)
		}
	}
}

func TestParseMCPServer(t *testing.T) {
	c, err := ParseMCPServer(map[string]string{"POSTGRES_PASSWORD": "p"})
	if err != nil || c.ScheduleFile != "data/schedule.json" || c.WeatherTimeout != 5*time.Second ||
		c.DevOwnerID != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	for key, value := range map[string]string{
		"WEATHER_FORECAST_URL":    "ftp://x",
		"WEATHER_TIMEOUT_SECONDS": "0",
		"MCP_TRUST_SECRET":        "short",
		"MCP_DEV_OWNER_ID":        "-1",
	} {
		if _, err := ParseMCPServer(map[string]string{key: value}); err == nil {
			t.Errorf("%s=%q должно быть отклонено", key, value)
		}
	}
}
