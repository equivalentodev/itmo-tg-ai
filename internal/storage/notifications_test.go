package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/trace"
)

var notifyNow = time.Date(2026, 12, 20, 8, 0, 0, 0, time.FixedZone("MSK", 3*3600))

func registerDestination(t *testing.T, s *Store, ctx context.Context, actor int64) {
	t.Helper()
	if err := s.RememberPrivateChat(ctx, actor, actor); err != nil {
		t.Fatal(err)
	}
}

func createTestReminder(t *testing.T, s *Store, ctx context.Context, actor int64, key string, due time.Time) int64 {
	t.Helper()
	r, err := NewReminderStore(s.pool).AddReminder(ctx, actor, key, key, due, "Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func TestIntegrationNotificationLeaseAndRestart(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	registerDestination(t, s, ctx, 1)
	createTestReminder(t, s, ctx, 1, "due", notifyNow)
	run := func() error { return s.PrepareReminders(ctx, notifyNow) }
	if err := errors.Join(run(), run()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() { errs <- run() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM notification_jobs").Scan(&count); err != nil || count != 1 {
		t.Fatalf("jobs=%d, err=%v", count, err)
	}

	claims := make(chan domain.NotificationJob, 2)
	for range 2 {
		wg.Go(func() {
			j, ok, err := s.ClaimNotification(ctx, notifyNow, trace.NewID())
			if err != nil {
				t.Error(err)
			}
			if ok {
				claims <- j
			}
		})
	}
	wg.Wait()
	close(claims)
	job, ok := <-claims
	if !ok || len(claims) != 0 {
		t.Fatal("ожидался один исполнитель")
	}
	if id, ok, err := s.BeginNotificationSend(ctx, job, "напоминание", notifyNow, domain.NotificationSettings{}); err != nil || !ok || id != 1 {
		t.Fatalf("begin id=%d ok=%v err=%v", id, ok, err)
	}
	restart := NewStore(open())
	if _, ok, err := restart.ClaimNotification(ctx, notifyNow.Add(89*time.Second), trace.NewID()); err != nil || ok {
		t.Fatalf("активная аренда потеряна: ok=%v err=%v", ok, err)
	}
	next, ok, err := restart.ClaimNotification(ctx, notifyNow.Add(90*time.Second), trace.NewID())
	if err != nil || !ok || next.EventID != job.EventID || next.Attempts != 1 || next.LeaseID == job.LeaseID {
		t.Fatalf("продолжение после перезапуска: %+v %v %v", next, ok, err)
	}
}

type stubSender struct {
	calls []string
	errs  []error
}

func (s *stubSender) SendNotification(_ context.Context, _ int64, body string) error {
	s.calls = append(s.calls, body)
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return err
	}
	return nil
}

func notificationService(t *testing.T, store *Store, now *time.Time, tools assistant.Toolbox, weather mcpserver.WeatherProvider) *assistant.Service {
	t.Helper()
	s := assistant.NewService(store, nil, assistant.Limits{}, nil)
	err := s.EnableAgent(assistant.AgentOptions{Store: store, Tools: tools, DefaultZone: "Europe/Moscow", Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	s.EnableSupervisor(store)
	s.EnableNotifications(store, weather)
	return s
}

func TestIntegrationNotificationAttemptsAndMissed(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	for _, actor := range []int64{1, 2, 3} {
		registerDestination(t, s, ctx, actor)
	}
	now := notifyNow
	service := notificationService(t, s, &now, nil, nil)
	sentID := createTestReminder(t, s, ctx, 1, "due", now.Add(-15*time.Minute))
	missedID := createTestReminder(t, s, ctx, 1, "old", now.Add(-15*time.Minute-time.Second))
	futureID := createTestReminder(t, s, ctx, 1, "future", now.Add(time.Hour))
	retry := createTestReminder(t, s, ctx, 2, "repeat", now.Add(-5*time.Minute))
	permanent := createTestReminder(t, s, ctx, 3, "permanent", now)
	temporaryError := &assistant.DeliveryError{Temporary: true, Code: "telegram_unavailable"}
	permanentError := &assistant.DeliveryError{Code: "telegram_rejected"}
	sender := &stubSender{errs: []error{nil, temporaryError, permanentError, temporaryError, temporaryError}}
	for _, shift := range []time.Duration{0, 15 * time.Second, 30 * time.Second} {
		now = now.Add(shift)
		if err := service.NotificationTick(ctx, sender); err != nil {
			t.Fatal(err)
		}
	}
	if len(sender.calls) != 5 || !strings.Contains(sender.calls[0], "задержкой") {
		t.Fatalf("отправки: %v", sender.calls)
	}
	for id, expect := range map[int64]struct {
		status   string
		attempts int
	}{
		sentID: {"sent", 1}, retry: {"failed", 3}, permanent: {"failed", 1},
	} {
		var status string
		var attempts int
		err := s.pool.QueryRow(ctx, "SELECT status,attempts FROM notification_jobs WHERE reminder_id=$1", id).Scan(&status, &attempts)
		if err != nil || status != expect.status || attempts != expect.attempts {
			t.Fatalf("reminder %d: %s %d %v", id, status, attempts, err)
		}
	}
	var oldMissed, futureTouched bool
	err := s.pool.QueryRow(ctx, `SELECT (SELECT missed_at IS NOT NULL FROM reminders WHERE id=$1),
		(SELECT sent_at IS NOT NULL OR missed_at IS NOT NULL FROM reminders WHERE id=$2)`, missedID, futureID).Scan(&oldMissed, &futureTouched)
	if err != nil || !oldMissed || futureTouched {
		t.Fatalf("границы: old=%v future=%v err=%v", oldMissed, futureTouched, err)
	}
}

type briefingTools struct{}

func (briefingTools) Tools(context.Context) ([]mcpclient.ToolInfo, error)     { return nil, nil }
func (briefingTools) Validate(context.Context, string, json.RawMessage) error { return nil }
func (briefingTools) Call(_ context.Context, name string, args json.RawMessage, _ map[string]any) (json.RawMessage, error) {
	switch name {
	case "get_schedule":
		var q struct{ Date string }
		_ = json.Unmarshal(args, &q)
		return json.Marshal(mcpserver.ScheduleOut{Date: q.Date, Timezone: "Europe/Moscow", Lessons: []mcpserver.Lesson{}})
	case "search_materials":
		return nil, &mcpclient.Error{Code: "unavailable"}
	}
	return nil, errors.New("неожиданный вызов")
}

type failingForecast struct{}

func (failingForecast) FindPlaces(context.Context, string) ([]mcpserver.Place, error) {
	return nil, nil
}
func (failingForecast) Current(context.Context, mcpserver.Place) (mcpserver.Weather, error) {
	return mcpserver.Weather{}, mcpserver.ErrWeatherUnavailable
}

func TestIntegrationCityConsentPartialBriefingAndTrace(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	if err := s.RememberPrivateChat(ctx, 1, 2); err == nil {
		t.Fatal("принята подмена адреса")
	}
	registerDestination(t, s, ctx, 1)
	if err := s.SetTimezone(ctx, 1, "Europe/Moscow"); err != nil {
		t.Fatal(err)
	}
	id := trace.NewID()
	if err := s.ProposeCity(ctx, 1, domain.City{Name: "Тестовый город"}, id, notifyNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetBriefing(ctx, 1, true); err != nil || ok {
		t.Fatalf("включена без подтверждённого города: %v %v", ok, err)
	}
	if ok, err := s.ResolveCity(ctx, 2, id, true, notifyNow); err != nil || ok {
		t.Fatalf("чужая кнопка принята: %v %v", ok, err)
	}
	if ok, err := s.ResolveCity(ctx, 1, id, true, notifyNow); err != nil || !ok {
		t.Fatalf("город не подтверждён: %v %v", ok, err)
	}
	if ok, err := s.SetBriefing(ctx, 1, true); err != nil || !ok {
		t.Fatalf("сводка не включена: %v %v", ok, err)
	}
	now := notifyNow.Add(time.Hour)
	service := notificationService(t, s, &now, briefingTools{}, failingForecast{})
	sender := &stubSender{}
	for range 2 {
		if err := service.NotificationTick(ctx, sender); err != nil {
			t.Fatal(err)
		}
	}
	if len(sender.calls) != 1 {
		t.Fatalf("сводки: %v", sender.calls)
	}
	for _, want := range []string{"пар нет", "на сегодня нет", "наблюдение недоступно", "материалы недоступны", "09:00", "Europe/Moscow"} {
		if !strings.Contains(sender.calls[0], want) {
			t.Errorf("в сводке отсутствует %q", want)
		}
	}
	data, ok, err := s.GetTrace(ctx, 1, "last")
	if err != nil || !ok || len(data.Spans) < 4 {
		t.Fatalf("трасса: %+v %v %v", data, ok, err)
	}
	if _, ok, err := s.GetTrace(ctx, 2, data.ID); err != nil || ok {
		t.Fatalf("чужая трасса: %v %v", ok, err)
	}
	encoded, _ := json.Marshal(data.Spans)
	if strings.Contains(string(encoded), "Тестовый город") || strings.Contains(string(encoded), "расписание") {
		t.Fatal("содержимое сводки в трассе")
	}
}

func TestIntegrationBriefingCancelBeforeSend(t *testing.T) {
	open, ctx := connectTest(t)
	s := NewStore(open())
	now := notifyNow
	registerDestination(t, s, ctx, 1)
	if err := s.SetTimezone(ctx, 1, "Europe/Moscow"); err != nil {
		t.Fatal(err)
	}
	id := trace.NewID()
	if err := s.ProposeCity(ctx, 1, domain.City{Name: "Тест"}, id, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ResolveCity(ctx, 1, id, true, now); err != nil || !ok {
		t.Fatalf("подтверждение: %v %v", ok, err)
	}
	if ok, err := s.SetBriefing(ctx, 1, true); err != nil || !ok {
		t.Fatalf("согласие: %v %v", ok, err)
	}
	if err := s.PrepareBriefing(ctx, 1, now.Format(time.DateOnly), now); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetBriefing(ctx, 1, false); err != nil || !ok {
		t.Fatalf("отключение: %v %v", ok, err)
	}
	service := notificationService(t, s, &now, briefingTools{}, failingForecast{})
	sender := &stubSender{}
	if err := service.NotificationTick(ctx, sender); err != nil {
		t.Fatal(err)
	}
	var status string
	err := s.pool.QueryRow(ctx, "SELECT status FROM notification_jobs WHERE actor_id=1").Scan(&status)
	if err != nil || status != "cancelled" || len(sender.calls) != 0 {
		t.Fatalf("сводка после отзыва согласия: %s %d %v", status, len(sender.calls), err)
	}
}
