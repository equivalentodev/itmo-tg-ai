package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestLoggerHidesSecretsInMessageAttrsAndErrors(t *testing.T) {
	// Arrange
	var buf bytes.Buffer
	log := New(&buf, slog.LevelInfo, []string{"sk-live-key", "db-pass"})

	// Act
	log.With("dsn", "postgres://bot:db-pass@127.0.0.1/bot").Info("ключ sk-live-key",
		"error", errors.New("Post https://api.telegram.org/bot123456:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/getUpdates: EOF"),
		"proxy", "socks5://user:pw@proxy.example:1080",
		slog.Group("g", "inner", "db-pass"))

	// Assert
	out := buf.String()
	for _, leak := range []string{"sk-live-key", "db-pass", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "user:pw"} {
		if strings.Contains(out, leak) {
			t.Errorf("в логе остался секрет %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "[скрыто]") {
		t.Errorf("нет пометки [скрыто]:\n%s", out)
	}
}
