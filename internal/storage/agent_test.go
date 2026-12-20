package storage

import (
	"errors"
	"sync"
	"testing"
	"time"

	"itmo-tg-ai/internal/domain"
)

// Интеграционные тесты ЛР2 (make test-integration).

func pending(id string, chatID, updateID int64) domain.PendingAction {
	return domain.PendingAction{ID: id, ChatID: chatID, SourceUpdateID: updateID, Text: "отчёт",
		RemindAt: time.Date(2030, 1, 1, 10, 0, 0, 0, time.UTC), Timezone: "Europe/Moscow"}
}

const (
	id1 = "11111111-1111-4111-8111-111111111111"
	id2 = "22222222-2222-4222-8222-222222222222"
	id3 = "33333333-3333-4333-8333-333333333333"
)

func TestIntegrationTimezone(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())

	empty, err := s.GetTimezone(ctx, 1)
	if err != nil || empty != "" {
		t.Fatalf("новый пользователь: %q %v", empty, err)
	}
	if err := s.SetTimezone(ctx, 1, "Asia/Tbilisi"); err != nil {
		t.Fatal(err)
	}
	// Переживает «перезапуск» и не трогает режим.
	s2 := NewStore(open())
	tz, _ := s2.GetTimezone(ctx, 1)
	st, _ := s2.GetSettings(ctx, 1)
	if tz != "Asia/Tbilisi" || st.Mode != domain.DefaultMode {
		t.Fatalf("tz=%q mode=%q", tz, st.Mode)
	}
}

func TestIntegrationPendingIsolation(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())

	// Повтор одного update — то же действие.
	a, created, err := s.CreatePending(ctx, pending(id1, 1, 100), 5*time.Minute)
	if err != nil || !created {
		t.Fatal(err)
	}
	again, created, err := s.CreatePending(ctx, pending(id2, 1, 100), 5*time.Minute)
	if err != nil || created || again.ID != a.ID {
		t.Fatalf("повтор update: %+v created=%v err=%v", again, created, err)
	}

	// Чужой пользователь не может подтвердить или отменить.
	var st *domain.ActionStateError
	if _, err := s.ClaimPending(ctx, 2, id1); !errors.As(err, &st) || st.Status != "" {
		t.Fatalf("чужое подтверждение: %v", err)
	}
	if err := s.CancelPending(ctx, 2, id1); !errors.As(err, &st) || st.Status != "" {
		t.Fatalf("чужая отмена: %v", err)
	}

	// Новое действие делает старое недействительным.
	if _, _, err := s.CreatePending(ctx, pending(id2, 1, 101), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimPending(ctx, 1, id1); !errors.As(err, &st) || st.Status != domain.ActionSuperseded {
		t.Fatalf("старое действие: %v", err)
	}

	// Подтверждение, выполнение, повторное нажатие.
	got, err := s.ClaimPending(ctx, 1, id2)
	if err != nil || got.Status != domain.ActionExecuting {
		t.Fatalf("claim: %+v %v", got, err)
	}
	if err := s.CompletePending(ctx, id2, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimPending(ctx, 1, id2); !errors.As(err, &st) || st.Status != domain.ActionDone || st.ReminderID != 42 {
		t.Fatalf("повтор после выполнения: %v", err)
	}

	// Истечение срока.
	if _, _, err := s.CreatePending(ctx, pending(id3, 1, 102), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := s.ClaimPending(ctx, 1, id3); !errors.As(err, &st) || st.Status != domain.ActionExpired {
		t.Fatalf("истечение: %v", err)
	}
}

func TestIntegrationConcurrentClaimHasOneWinner(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	if _, _, err := s.CreatePending(ctx, pending(id1, 1, 100), 5*time.Minute); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 20 {
		wg.Go(func() {
			if _, err := s.ClaimPending(ctx, 1, id1); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if wins != 1 {
		t.Fatalf("подтверждений прошло: %d, want 1", wins)
	}
}

func TestIntegrationAddReminder(t *testing.T) {
	// Тест 9: тот же ключ идемпотентности — одна запись, даже при конкурентных вызовах.
	open, ctx := connectTest(t)
	r := NewReminderStore(open())
	at := time.Date(2030, 1, 1, 10, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	results := make(chan domain.Reminder, 10)
	for range 10 {
		wg.Go(func() {
			rem, err := r.AddReminder(ctx, 1, "action-1", "отчёт", at, "Europe/Moscow")
			if err != nil {
				t.Error(err)
				return
			}
			results <- rem
		})
	}
	wg.Wait()
	close(results)

	created, ids := 0, map[int64]bool{}
	for rem := range results {
		ids[rem.ID] = true
		if rem.Created {
			created++
		}
	}
	n, _ := r.CountReminders(ctx, 1)
	if n != 1 || created != 1 || len(ids) != 1 {
		t.Fatalf("записей %d, created=%d, разных id %d", n, created, len(ids))
	}
	// Ключ чужого владельца не возвращает чужую запись.
	if _, err := r.AddReminder(ctx, 2, "action-1", "x", at, "UTC"); !errors.Is(err, ErrActionKeyOwner) {
		t.Fatalf("чужой ключ: %v", err)
	}
}

func TestIntegrationAudit(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())

	if _, ok, err := s.LastAudit(ctx, 1); ok || err != nil {
		t.Fatalf("пустой аудит: %v %v", ok, err)
	}
	for _, a := range []domain.AgentAction{domain.AgentRespond, domain.AgentCallTool} {
		if err := s.AddAudit(ctx, domain.AuditEvent{ChatID: 1, RequestID: "r", Action: a, Tool: "get_weather",
			ArgsSummary: "город «Казань»", Validation: "пройдена", Execution: "успешно", Reason: "погода",
			Duration: 1500 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.AddAudit(ctx, domain.AuditEvent{ChatID: 2, RequestID: "r", Action: domain.AgentRespond, Validation: "—", Execution: "—"})

	ev, ok, err := s.LastAudit(ctx, 1)
	if err != nil || !ok || ev.Action != domain.AgentCallTool || ev.Tool != "get_weather" ||
		ev.ArgsSummary != "город «Казань»" || ev.Duration != 1500*time.Millisecond {
		t.Fatalf("%+v %v", ev, err)
	}
}
