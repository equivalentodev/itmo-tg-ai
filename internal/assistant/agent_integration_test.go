package assistant_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/assistant"
	. "itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/storage"
)

// Тест 10 на настоящем PostgreSQL: повторная доставка update и конкурентное
// двойное подтверждение дают одно подготовленное действие и одно напоминание.
// Вся цепочка настоящая: сервис → MCP-клиент → MCP-сервер → reminders.
func TestIntegrationDuplicateUpdateAndConcurrentConfirm(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL не задан — интеграционный тест пропущен")
	}
	ctx := context.Background()
	pool := testPool(t, dsn)
	store, reminders := storage.NewStore(pool), storage.NewReminderStore(pool)

	const secret = "0123456789abcdef0123456789abcdef"
	clock := func() time.Time { return t0 }
	sched, _ := mcpserver.ParseSchedule([]byte(scheduleJSON))
	dial := func() (mcp.Transport, error) {
		srv, err := mcpserver.New(mcpserver.Deps{Weather: &fakeWeather{}, Schedule: sched,
			Reminders: reminders, TrustSecret: secret, Now: clock})
		if err != nil {
			return nil, err
		}
		st, ct := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, st, nil); err != nil {
			return nil, err
		}
		return ct, nil
	}
	fake := &FakeLLM{Reply: Script(
		reminderCall("отправить отчёт", "2026-10-13T18:30:00+03:00"),
		reminderCall("отправить отчёт", "2026-10-13T18:30:00+03:00"))}
	svc := assistant.NewService(store, fake, assistant.Limits{MaxMessages: 20, MaxChars: 16000}, nil)
	if err := svc.EnableAgent(assistant.AgentOptions{Store: store, Tools: mcpclient.New(dial, nil),
		TrustSecret: secret, DefaultZone: "Europe/Moscow", Now: clock}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetTimezone(ctx, alice, "Europe/Moscow"); err != nil {
		t.Fatal(err)
	}

	// Act 1: Telegram доставляет один и тот же update дважды (параллельно).
	var wg sync.WaitGroup
	replies := make([]assistant.Reply, 2)
	for i := range 2 {
		wg.Go(func() {
			r, err := svc.AskUpdate(ctx, alice, 555, "Напомни завтра в 18:30 отправить отчёт.", fmt.Sprint("req", i))
			if err != nil {
				t.Error(err)
			}
			replies[i] = r
		})
	}
	wg.Wait()

	var actions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pending_actions WHERE chat_id = $1`, alice).Scan(&actions); err != nil {
		t.Fatal(err)
	}
	if actions != 1 || replies[0].Confirm == nil || replies[0].Confirm.ID != replies[1].Confirm.ID {
		t.Fatalf("подготовленных действий: %d", actions)
	}

	// Act 2: десять одновременных нажатий «Подтвердить» (двойной клик, сетевые повторы).
	id := replies[0].Confirm.ID
	var mu sync.Mutex
	ok, inProgressOrDone := 0, 0
	for i := range 10 {
		wg.Go(func() {
			_, err := svc.ConfirmReminder(ctx, alice, id, fmt.Sprint("c", i))
			mu.Lock()
			defer mu.Unlock()
			var st *domain.ActionStateError
			switch {
			case err == nil:
				ok++
			case errors.As(err, &st) && (st.Status == domain.ActionExecuting || st.Status == domain.ActionDone):
				inProgressOrDone++
			default:
				t.Errorf("неожиданная ошибка: %v", err)
			}
		})
	}
	wg.Wait()

	// Assert: ровно одно напоминание.
	n, _ := reminders.CountReminders(ctx, alice)
	if ok != 1 || inProgressOrDone != 9 || n != 1 {
		t.Fatalf("успешных подтверждений %d, отклонённых %d, напоминаний %d", ok, inProgressOrDone, n)
	}
	// Ключ идемпотентности — id действия; запись принадлежит Алисе.
	var owner int64
	var key string
	_ = pool.QueryRow(ctx, `SELECT chat_id, action_key FROM reminders`).Scan(&owner, &key)
	if owner != alice || key != id {
		t.Fatalf("owner=%d key=%s", owner, key)
	}
	// /why видит последнее решение.
	if ev, found, _ := svc.LastDecision(ctx, alice); !found || ev.Tool != "add_reminder" {
		t.Fatalf("аудит: %+v", ev)
	}
}

// testPool — пул в отдельной схеме, удаляемой после теста.
func testPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_agent_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	cfg, _ := pgxpool.ParseConfig(dsn)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := storage.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if err := storage.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}
