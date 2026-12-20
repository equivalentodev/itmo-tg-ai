package trust

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	// Arrange
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	claims := Claims{ChatID: 42, ActionID: "a1", Timezone: "Europe/Moscow"}
	token := Sign("secret", claims, now, time.Minute)

	// Act
	got, err := Verify("secret", token, now.Add(30*time.Second))

	// Assert
	if err != nil || got.ChatID != 42 || got.ActionID != "a1" || got.Timezone != "Europe/Moscow" {
		t.Fatalf("Verify = %+v, %v", got, err)
	}
}

func TestVerifyRejectsForgedOrExpired(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	good := Sign("secret", Claims{ChatID: 42, ActionID: "a1", Timezone: "UTC"}, now, time.Minute)
	// Подмена владельца: тот же payload с другим chat_id, подпись старая.
	other := Sign("secret", Claims{ChatID: 7, ActionID: "a1", Timezone: "UTC"}, now, time.Minute)
	forged := strings.Split(other, ".")[0] + "." + strings.Split(good, ".")[1]

	cases := map[string]struct {
		secret, token string
		at            time.Time
	}{
		"пустой токен":     {"secret", "", now},
		"чужой секрет":     {"other", good, now},
		"подменён payload": {"secret", forged, now},
		"истёк":            {"secret", good, now.Add(2 * time.Minute)},
		"мусор":            {"secret", "abc", now},
		"секрет не задан":  {"", good, now},
	}
	for name, c := range cases {
		if _, err := Verify(c.secret, c.token, c.at); !errors.Is(err, ErrUntrusted) {
			t.Errorf("%s: ожидалась ErrUntrusted, получено %v", name, err)
		}
	}
}
