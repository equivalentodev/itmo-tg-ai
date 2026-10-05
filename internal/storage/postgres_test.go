package storage

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"itmo-tg-ai/internal/domain"
)

// Интеграционные тесты: make test-integration (нужен запущенный PostgreSQL из compose).
// Каждый тест работает в собственной схеме и удаляет её после себя.
func connectTest(t *testing.T) (func() *pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL не задан — интеграционный тест пропущен")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	var pools []*pgxpool.Pool
	t.Cleanup(func() {
		for _, p := range pools {
			p.Close()
		}
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	// open создаёт новый пул — так моделируется перезапуск приложения.
	open := func() *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		pool, err := ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
		pools = append(pools, pool)
		return pool
	}
	return open, ctx
}

func msg(role domain.Role, s string) domain.Message { return domain.Message{Role: role, Content: s} }

func TestStoreKeepsHistoryAndSettingsAcrossRestart(t *testing.T) {
	// Arrange
	open, ctx := connectTest(t)
	s := NewStore(open())
	if err := s.SetMode(ctx, 1, "translate"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTemperature(ctx, 1, 0.3); err != nil {
		t.Fatal(err)
	}
	st, _ := s.GetSettings(ctx, 1)
	if _, err := s.SaveExchange(ctx, 1, st.HistoryEpoch, "вопрос 1", "ответ 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveExchange(ctx, 1, st.HistoryEpoch, "вопрос 2", "ответ 2"); err != nil {
		t.Fatal(err)
	}

	// Act: новый пул и повторная миграция, как после перезапуска.
	restarted := NewStore(open())
	got, err := restarted.RecentMessages(ctx, 1, 3)
	st2, _ := restarted.GetSettings(ctx, 1)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.Message{
		msg(domain.RoleAssistant, "ответ 1"), msg(domain.RoleUser, "вопрос 2"), msg(domain.RoleAssistant, "ответ 2"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("история = %#v", got)
	}
	if st2.Mode != "translate" || st2.Temperature != 0.3 {
		t.Errorf("настройки = %+v", st2)
	}
}

func TestStoreIsolatesUsersOnResetAndModeSwitch(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	for _, id := range []int64{1, 2} {
		if _, err := s.SaveExchange(ctx, id, 0, "q", "a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetTemperature(ctx, 2, 1.0); err != nil {
		t.Fatal(err)
	}

	if err := s.ResetHistory(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMode(ctx, 2, "review"); err != nil {
		t.Fatal(err)
	}

	h1, _ := s.RecentMessages(ctx, 1, 10)
	h2, _ := s.RecentMessages(ctx, 2, 10)
	st1, _ := s.GetSettings(ctx, 1)
	st2, _ := s.GetSettings(ctx, 2)
	if len(h1) != 0 || len(h2) != 0 {
		t.Errorf("h1=%v h2=%v", h1, h2)
	}
	if st1.Mode != "study" || st1.Temperature != 0.7 {
		t.Errorf("пользователь 1: %+v", st1)
	}
	if st2.Mode != "review" || st2.Temperature != 1.0 {
		t.Errorf("пользователь 2: %+v", st2)
	}
}

func TestStoreResetKeepsOtherUserHistory(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	_, _ = s.SaveExchange(ctx, 1, 0, "q1", "a1")
	_, _ = s.SaveExchange(ctx, 2, 0, "q2", "a2")

	if err := s.ResetHistory(ctx, 1); err != nil {
		t.Fatal(err)
	}

	h2, _ := s.RecentMessages(ctx, 2, 10)
	if !reflect.DeepEqual(h2, []domain.Message{msg(domain.RoleUser, "q2"), msg(domain.RoleAssistant, "a2")}) {
		t.Errorf("история пользователя 2 = %#v", h2)
	}
}

func TestStoreSkipsExchangeFromOutdatedEpoch(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	_, _ = s.SaveExchange(ctx, 1, 0, "q", "a")
	before, _ := s.GetSettings(ctx, 1)
	_ = s.ResetHistory(ctx, 1)

	saved, err := s.SaveExchange(ctx, 1, before.HistoryEpoch, "поздний вопрос", "поздний ответ")

	h, _ := s.RecentMessages(ctx, 1, 10)
	if err != nil || saved || len(h) != 0 {
		t.Errorf("saved=%v err=%v history=%v", saved, err, h)
	}
}

func TestStoreRejectsUnsupportedTemperature(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())

	err := s.SetTemperature(ctx, 1, 0.5)

	if err == nil {
		t.Error("ограничение CHECK должно отклонить 0.5")
	}
}
