package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
)

const (
	cityOK = "city:ok:"
	cityNo = "city:no:"
)

func cityLabel(city domain.City) string {
	parts := []string{city.Name}
	if city.Country != "" {
		parts = append(parts, city.Country)
	}
	if city.Region != "" {
		parts = append(parts, city.Region)
	}
	return strings.Join(parts, ", ")
}

func (h *Handler) onNotificationCommand(ctx context.Context, log *slog.Logger, chatID int64, cmd, args string) {
	switch cmd {
	case "city":
		if args == "" {
			h.reply(ctx, log, chatID, "Укажите город, например /city Казань, Россия.", nil)
			return
		}
		ctx, finish := h.svc.StartTrace(ctx, chatID, "", "city")
		delivered := false
		defer func() { finish(delivered) }()
		proposal, err := h.svc.ProposeCity(ctx, chatID, args)
		if err != nil {
			h.reply(ctx, log, chatID, "Не удалось подготовить город. Проверьте название и при необходимости уточните страну или регион.", nil)
			return
		}
		if proposal.ID == "" {
			lines := []string{"Найдено несколько мест. Повторите /city, указав страну или регион."}
			for _, place := range proposal.Options {
				lines = append(lines, "• "+cityLabel(place))
			}
			delivered = h.reply(ctx, log, chatID, strings.Join(lines, "\n"), nil)
			return
		}
		buttons := [][]Button{{
			{Text: "Подтвердить город", Data: cityOK + proposal.ID}, {Text: "Отменить", Data: cityNo + proposal.ID},
		}}
		delivered = h.reply(ctx, log, chatID, "Город для сводки — "+cityLabel(proposal.Options[0])+". Подтверждение действует пять минут.", buttons)
	case "briefing_on", "briefing_off":
		enable := cmd == "briefing_on"
		ok, err := h.svc.SetBriefing(ctx, chatID, enable)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		if !ok {
			h.reply(ctx, log, chatID, "Сначала укажите часовой пояс через /timezone и подтвердите город через /city.", nil)
			return
		}
		if enable {
			h.reply(ctx, log, chatID, "Ежедневная сводка включена на 08:00 по вашему времени.", nil)
		} else {
			h.reply(ctx, log, chatID, "Ежедневная сводка отключена.", nil)
		}
	case "notifications":
		settings, err := h.svc.NotificationSettings(ctx, chatID)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		city, tz, enabled := "не выбран", settings.Timezone, "выключена"
		if settings.City != nil {
			city = cityLabel(*settings.City)
		}
		if tz == "" {
			tz = "не задан"
		}
		if settings.BriefingEnabled {
			enabled = "включена на 08:00"
		}
		h.reply(ctx, log, chatID, fmt.Sprintf("Город — %s.\nЧасовой пояс — %s.\nЕжедневная сводка — %s.", city, tz, enabled), nil)
	case "trace":
		if args == "" {
			args = "last"
		}
		t, ok, err := h.svc.Trace(ctx, chatID, args)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		if !ok {
			h.reply(ctx, log, chatID, "Трасса не найдена.", nil)
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Трасса %s\n", t.ID)
		for i, span := range t.Spans {
			fmt.Fprintf(&b, "%d. %s · %s · %s · %d мс", i+1, span.Component, span.Operation, span.Status, span.Finished.Sub(span.Started).Milliseconds())
			if span.Tool != "" {
				fmt.Fprint(&b, " · ", span.Tool)
			}
			if span.Code != "" {
				fmt.Fprint(&b, " · ", span.Code)
			}
			if span.Route != "" {
				fmt.Fprint(&b, " · маршрут ", span.Route)
			}
			fmt.Fprintln(&b)
		}
		for _, part := range Split(b.String(), MaxMessageLen) {
			if !h.reply(ctx, log, chatID, part, nil) {
				return
			}
		}
	}
}

func (h *Handler) onCityCallback(ctx context.Context, log *slog.Logger, cq *models.CallbackQuery) {
	accept := strings.HasPrefix(cq.Data, cityOK)
	id := strings.TrimPrefix(strings.TrimPrefix(cq.Data, cityOK), cityNo)
	ok, err := h.svc.ResolveCity(ctx, cq.From.ID, id, accept)
	switch {
	case err != nil:
		h.answer(ctx, log, cq.ID, "Не выполнено")
		h.fail(ctx, log, cq.From.ID, err)
	case !ok:
		h.answer(ctx, log, cq.ID, "Выбор города устарел")
	case accept:
		h.answer(ctx, log, cq.ID, "Город сохранён")
		h.reply(ctx, log, cq.From.ID, "Город для сводки сохранён.", nil)
	default:
		h.answer(ctx, log, cq.ID, "Отменено")
	}
}

func (s BotSender) SendNotification(ctx context.Context, destination int64, text string) error {
	err := s.SendText(ctx, destination, text, nil)
	if err == nil {
		return nil
	}
	var limited *bot.TooManyRequestsError
	var migrated *bot.MigrateError
	switch {
	case errors.As(err, &limited):
		return &assistant.DeliveryError{Code: "telegram_rate_limit", Temporary: true, RetryAfter: time.Duration(limited.RetryAfter) * time.Second}
	case errors.Is(err, bot.ErrorForbidden), errors.Is(err, bot.ErrorUnauthorized),
		errors.Is(err, bot.ErrorBadRequest), errors.Is(err, bot.ErrorNotFound), errors.As(err, &migrated):
		return &assistant.DeliveryError{Code: "telegram_rejected"}
	default:
		return &assistant.DeliveryError{Code: "telegram_unavailable", Temporary: true}
	}
}
