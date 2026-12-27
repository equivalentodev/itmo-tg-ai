package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/timeutil"
	"itmo-tg-ai/internal/trace"
)

type CitySettingsReader interface {
	NotificationSettings(context.Context, int64) (domain.NotificationSettings, error)
}

type NotificationStore interface {
	CitySettingsReader
	RememberPrivateChat(context.Context, int64, int64) error
	ProposeCity(context.Context, int64, domain.City, string, time.Time) error
	ResolveCity(context.Context, int64, string, bool, time.Time) (bool, error)
	SetBriefing(context.Context, int64, bool) (bool, error)
	BriefingUsers(context.Context) ([]domain.NotificationSettings, error)
	PrepareReminders(context.Context, time.Time) error
	PrepareBriefing(context.Context, int64, string, time.Time) error
	ClaimNotification(context.Context, time.Time, string) (domain.NotificationJob, bool, error)
	BeginNotificationSend(context.Context, domain.NotificationJob, string, time.Time, domain.NotificationSettings) (int64, bool, error)
	FinishNotification(context.Context, domain.NotificationJob, string, string, time.Time, time.Time) error
	DayReminders(context.Context, int64, time.Time, time.Time) ([]domain.Reminder, error)
}

type NotificationSender interface {
	SendNotification(context.Context, int64, string) error
}

type DeliveryError struct {
	Code       string
	Temporary  bool
	RetryAfter time.Duration
}

func (e *DeliveryError) Error() string { return e.Code }

type notifications struct {
	store   NotificationStore
	weather mcpserver.WeatherProvider
}

func (s *Service) EnableNotifications(store NotificationStore, weather mcpserver.WeatherProvider) {
	s.notifications = &notifications{store: store, weather: weather}
}

func (s *Service) RememberPrivateChat(ctx context.Context, actor, destination int64) error {
	if s.notifications == nil {
		return nil
	}
	return s.notifications.store.RememberPrivateChat(ctx, actor, destination)
}

type CityProposal struct {
	ID      string
	Options []domain.City
}

func (s *Service) ProposeCity(ctx context.Context, actor int64, query string) (CityProposal, error) {
	if s.notifications == nil {
		return CityProposal{}, ErrAgentDisabled
	}
	query = strings.TrimSpace(query)
	if n := utf8.RuneCountInString(query); n < 1 || n > 100 {
		return CityProposal{}, errors.New("укажите город, при необходимости страну или регион")
	}
	ctx, end := trace.Begin(ctx, "notifications", "geocoding")
	places, err := s.notifications.weather.FindPlaces(ctx, query)
	if err != nil || len(places) == 0 {
		end(trace.Span{Status: "failed", Code: "geocoding_failed"})
		return CityProposal{}, errors.New("не удалось найти город. Уточните название, страну или регион")
	}
	end(trace.Span{})
	p := CityProposal{}
	for _, place := range places {
		p.Options = append(p.Options, domain.City{
			Name: place.Name, Country: place.Country, Region: place.Region, Latitude: place.Latitude, Longitude: place.Longitude,
		})
	}
	if len(p.Options) == 1 {
		p.ID = trace.NewID()
		if err := s.notifications.store.ProposeCity(ctx, actor, p.Options[0], p.ID, s.Now().Add(PendingTTL)); err != nil {
			return CityProposal{}, err
		}
	}
	return p, nil
}

func (s *Service) ResolveCity(ctx context.Context, actor int64, id string, accept bool) (bool, error) {
	if s.notifications == nil {
		return false, ErrAgentDisabled
	}
	return s.notifications.store.ResolveCity(ctx, actor, id, accept, s.Now())
}

func (s *Service) NotificationSettings(ctx context.Context, actor int64) (domain.NotificationSettings, error) {
	if s.notifications == nil {
		return domain.NotificationSettings{}, ErrAgentDisabled
	}
	return s.notifications.store.NotificationSettings(ctx, actor)
}

func (s *Service) SetBriefing(ctx context.Context, actor int64, enable bool) (bool, error) {
	if s.notifications == nil {
		return false, ErrAgentDisabled
	}
	return s.notifications.store.SetBriefing(ctx, actor, enable)
}

func briefingWindow(now time.Time, loc *time.Location) (time.Time, bool) {
	local := now.In(loc)
	due := time.Date(local.Year(), local.Month(), local.Day(), 8, 0, 0, 0, loc)
	return due, !now.Before(due) && !now.After(due.Add(time.Hour))
}

// RunNotifications processes persisted work immediately and on each tick until cancellation.
func (s *Service) RunNotifications(ctx context.Context, sender NotificationSender) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		tickCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := s.NotificationTick(tickCtx, sender)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.log.Warn("ошибка фоновой обработки", "code", "notification_tick_failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) NotificationTick(ctx context.Context, sender NotificationSender) error {
	if s.notifications == nil {
		return ErrAgentDisabled
	}
	n := s.notifications
	now := s.Now()
	var runErrors []error
	if err := n.store.PrepareReminders(ctx, now); err != nil {
		runErrors = append(runErrors, err)
	}
	users, err := n.store.BriefingUsers(ctx)
	if err != nil {
		runErrors = append(runErrors, err)
	}
	for _, user := range users {
		loc, err := timeutil.LoadZone(user.Timezone)
		if err != nil {
			continue
		}
		if due, eligible := briefingWindow(now, loc); eligible {
			if err := n.store.PrepareBriefing(ctx, user.ActorID, due.Format(time.DateOnly), due); err != nil {
				runErrors = append(runErrors, err)
			}
		}
	}
	for range 20 {
		if ctx.Err() != nil {
			break
		}
		job, ok, err := n.store.ClaimNotification(ctx, s.Now(), trace.NewID())
		if err != nil {
			return errors.Join(append(runErrors, err)...)
		}
		if !ok {
			break
		}
		if err := s.deliver(ctx, sender, job); err != nil {
			runErrors = append(runErrors, err)
		}
	}
	return errors.Join(runErrors...)
}

func (s *Service) deliver(ctx context.Context, sender NotificationSender, job domain.NotificationJob) (runErr error) {
	ctx = trace.Start(ctx, job.ActorID, trace.NewID())
	ctx, end := trace.Begin(ctx, "notifications", string(job.Kind))
	outcome := trace.Span{}
	defer func() {
		if runErr != nil {
			outcome.Status, outcome.Code = "failed", "storage_error"
		}
		end(outcome)
		s.saveTrace(ctx)
	}()
	now := s.Now()
	finish := func(status, code string, next time.Time) error {
		outcome.Status, outcome.Code = status, code
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return s.notifications.store.FinishNotification(saveCtx, job, status, code, s.Now(), next)
	}
	settings, err := s.notifications.store.NotificationSettings(ctx, job.ActorID)
	if err != nil {
		return err
	}
	if settings.ActorID != job.ActorID || settings.DestinationChatID <= 0 ||
		(job.Kind == domain.DailyBriefing && (!settings.BriefingEnabled || settings.City == nil)) {
		return finish("cancelled", "delivery_disabled", now)
	}
	if now.After(job.Deadline) {
		return finish("missed", "deadline", now)
	}

	body := job.Body
	switch job.Kind {
	case domain.DailyBriefing:
		loc, err := timeutil.LoadZone(settings.Timezone)
		if err != nil {
			return finish("cancelled", "invalid_timezone", now)
		}
		due, eligible := briefingWindow(now, loc)
		if !eligible || !due.Equal(job.DueAt) {
			return finish("missed", "deadline", now)
		}
		body = s.briefing(ctx, settings, now.In(loc))
	case domain.ReminderDelivery:
		if job.Attempts == 0 {
			body = "Напоминание\n" + body
		}
	default:
		return finish("failed", "invalid_job", now)
	}
	now = s.Now()
	if now.After(job.Deadline) {
		return finish("missed", "deadline", now)
	}
	destination, allowed, err := s.notifications.store.BeginNotificationSend(ctx, job, body, now, settings)
	if err != nil {
		return err
	}
	if !allowed {
		return finish("cancelled", "delivery_disabled", now)
	}
	if destination <= 0 || destination != settings.DestinationChatID || destination != job.ActorID {
		return finish("failed", "invalid_destination", now)
	}
	if job.Kind == domain.ReminderDelivery && now.After(job.DueAt) {
		body += "\nДоставлено с задержкой."
	}
	sendCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	sendCtx, sent := trace.Begin(sendCtx, "telegram", "send_notification")
	err = sender.SendNotification(sendCtx, destination, body)
	if err == nil {
		sent(trace.Span{})
		return finish("sent", "", now)
	}
	var delivery *DeliveryError
	if !errors.As(err, &delivery) {
		delivery = &DeliveryError{Code: "telegram_error", Temporary: true}
	}
	code := delivery.Code
	switch code {
	case "telegram_rate_limit", "telegram_rejected", "telegram_unavailable", "telegram_error":
	default:
		code = "telegram_error"
	}
	sent(trace.Span{Status: "failed", Code: code})
	if !delivery.Temporary || job.Attempts+1 >= 3 {
		return finish("failed", code, now)
	}
	next := s.Now().Add(max(time.Duration(job.Attempts+1)*15*time.Second, delivery.RetryAfter))
	if next.After(job.Deadline) {
		return finish("missed", "deadline", next)
	}
	return finish("pending", code, next)
}

func (s *Service) briefing(ctx context.Context, settings domain.NotificationSettings, local time.Time) string {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	loc := local.Location()
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	q := AgentRequest{ActorID: settings.ActorID, Intent: "daily_briefing", OccurredAt: local, Timezone: loc.String()}
	q.TraceID, q.RequestID = trace.Info(ctx)

	var wg sync.WaitGroup
	lines := make([]string, 4)
	wg.Go(func() {
		q := q
		q.Text = local.Format(time.DateOnly)
		facts := s.briefingFacts(ctx, Schedule, q, "get_schedule", map[string]string{"date": q.Text})
		switch {
		case facts.Schedule == nil:
			lines[0] = "Занятия: расписание недоступно."
		case len(facts.Schedule.Lessons) == 0:
			lines[0] = "Занятия: пар нет."
		default:
			lessons := []string{"Занятия"}
			for _, lesson := range facts.Schedule.Lessons {
				lessons = append(lessons, fmt.Sprintf("• %s %s (%s)", lesson.Start, lesson.Title, lesson.Location))
			}
			lines[0] = strings.Join(lessons, "\n")
		}
	})
	wg.Go(func() {
		readCtx, end := trace.Begin(ctx, "notifications", "read_reminders")
		reminders, err := s.notifications.store.DayReminders(readCtx, settings.ActorID, start, start.AddDate(0, 0, 1))
		switch {
		case err != nil:
			end(trace.Span{Status: "failed", Code: "storage_error"})
			lines[1] = "Напоминания: данные недоступны."
		case len(reminders) == 0:
			end(trace.Span{})
			lines[1] = "Напоминания: на сегодня нет."
		default:
			end(trace.Span{})
			items := []string{"Напоминания"}
			for _, r := range reminders[:min(len(reminders), 8)] {
				items = append(items, "• "+r.RemindAt.In(loc).Format("15:04")+" "+truncate(r.Text, 100))
			}
			if len(reminders) > 8 {
				items = append(items, "• Есть и другие напоминания на сегодня.")
			}
			lines[1] = strings.Join(items, "\n")
		}
	})
	wg.Go(func() {
		weatherCtx, end := trace.Begin(ctx, "lifestyle", "saved_city_weather")
		city := *settings.City
		w, err := s.notifications.weather.Current(weatherCtx, mcpserver.Place{
			Name: city.Name, Country: city.Country, Region: city.Region, Latitude: city.Latitude, Longitude: city.Longitude,
		})
		if err != nil {
			end(trace.Span{Status: "failed", Code: "weather_unavailable"})
			lines[2] = "Погода: наблюдение недоступно."
			return
		}
		end(trace.Span{})
		lines[2] = fmt.Sprintf("Погода: %s, %.1f °C, %s. Ветер %.1f м/с.", city.Name, w.TemperatureC, w.Conditions(), w.WindSpeed)
	})
	wg.Go(func() {
		q := q
		topics := []string{"MCP", "PostgreSQL", "Go"}
		q.Text = topics[local.YearDay()%len(topics)]
		facts := s.briefingFacts(ctx, Knowledge, q, mcpserver.ToolMaterials, map[string]any{"query": q.Text, "limit": 1})
		switch {
		case facts.Knowledge == nil:
			lines[3] = "Учебный фокус: материалы недоступны."
		case len(facts.Knowledge.Matches) == 0:
			lines[3] = "Учебный фокус: подходящий материал не найден."
		default:
			doc := facts.Knowledge.Matches[0]
			focus, _, _ := strings.Cut(doc.Excerpt, ". ")
			lines[3] = fmt.Sprintf("Учебный фокус: повторите тему «%s». %s [%s]", doc.Title, strings.TrimRight(focus, ".")+".", doc.ID)
			if url := materialURL(doc.ID); url != "" {
				lines[3] += "\n" + url
			}
		}
	})
	wg.Wait()
	return truncate("Ежедневная сводка\nПодготовлена "+local.Format("02.01.2006 15:04")+" ("+settings.Timezone+")\n\n"+strings.Join(lines, "\n\n"), 1900)
}

func (s *Service) briefingFacts(ctx context.Context, target Target, q AgentRequest, name string, args any) Facts {
	if !q.valid() {
		return Facts{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return Facts{}
	}
	out, err := s.callTool(ctx, target, q.Intent, name, raw, nil)
	var facts Facts
	if err != nil || !captureFacts(&facts, name, out) {
		return Facts{}
	}
	return facts
}
