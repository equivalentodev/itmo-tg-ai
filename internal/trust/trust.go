// Package trust — доверенный контекст вызова add_reminder.
//
// Владельца напоминания знает только бот (из Telegram update). Модель его не
// формирует. Бот передаёт серверу подписанный токен в _meta запроса tools/call:
//
//	base64url(JSON{chat_id, action_id, timezone, exp}) + "." + base64url(HMAC-SHA256)
//
// Секрет знают только бот и запущенный им MCP-сервер, поэтому посторонний
// MCP-клиент (например, Inspector) не может создать напоминание от чужого имени,
// а подмена любого поля ломает подпись.
package trust

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// MetaKey — ключ в _meta запроса tools/call.
const MetaKey = "itmo-tg-ai/owner"

// Claims — что бот подтверждает серверу.
type Claims struct {
	ChatID   int64  `json:"chat_id"`   // владелец напоминания
	ActionID string `json:"action_id"` // подтверждённое действие — ключ идемпотентности
	Timezone string `json:"timezone"`  // IANA-зона пользователя
	Exp      int64  `json:"exp"`       // срок действия токена, Unix-секунды
}

// ErrUntrusted — токена нет, он испорчен, подписан другим секретом или истёк.
var ErrUntrusted = errors.New("нет доверенного контекста владельца")

// NewSecret — 32 случайных байта в hex для MCP_TRUST_SECRET.
func NewSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Sign выпускает токен. ttl — сколько токен действителен (короткий: один вызов).
func Sign(secret string, c Claims, now time.Time, ttl time.Duration) string {
	c.Exp = now.Add(ttl).Unix()
	payload, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(payload)
	return p + "." + base64.RawURLEncoding.EncodeToString(mac(secret, p))
}

// Verify проверяет подпись и срок и возвращает утверждения.
func Verify(secret, token string, now time.Time) (Claims, error) {
	if secret == "" || token == "" {
		return Claims{}, ErrUntrusted
	}
	p, sig, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, ErrUntrusted
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	// hmac.Equal сравнивает за постоянное время — не подсказывает подпись по таймингу.
	if err != nil || !hmac.Equal(got, mac(secret, p)) {
		return Claims{}, ErrUntrusted
	}
	raw, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return Claims{}, ErrUntrusted
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil || c.ChatID == 0 || c.ActionID == "" || c.Timezone == "" {
		return Claims{}, ErrUntrusted
	}
	if now.Unix() > c.Exp {
		return Claims{}, ErrUntrusted
	}
	return c, nil
}

func mac(secret, payload string) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(payload))
	return h.Sum(nil)
}
