package telegram

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
)

// Команды и кнопки ЛР2. Логика — в assistant.Service, здесь только ввод/вывод.

// onTools — /tools: список инструментов, полученный от MCP-сервера.
func (h *Handler) onTools(ctx context.Context, log *slog.Logger, chatID int64) {
	tools, err := h.svc.ToolList(ctx)
	if err != nil {
		log.Warn("/tools: инструменты недоступны", "error", err)
		h.reply(ctx, log, chatID, textToolsUnavailable, nil)
		return
	}
	h.reply(ctx, log, chatID, toolsText(tools), nil)
}

// onTimezone — /timezone [зона].
func (h *Handler) onTimezone(ctx context.Context, log *slog.Logger, chatID int64, args string) {
	if args == "" {
		tz, err := h.svc.Timezone(ctx, chatID)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		h.reply(ctx, log, chatID, timezoneShowText(tz, h.svc.Now()), nil)
		return
	}
	loc, err := h.svc.SetTimezone(ctx, chatID, args)
	if errors.Is(err, assistant.ErrUnknownTimezone) {
		h.reply(ctx, log, chatID, textBadTimezone, nil)
		return
	}
	if err != nil {
		h.fail(ctx, log, chatID, err)
		return
	}
	h.reply(ctx, log, chatID, timezoneSetText(loc, h.svc.Now()), nil)
}

// onWhy — /why: последнее решение агента из аудита.
func (h *Handler) onWhy(ctx context.Context, log *slog.Logger, chatID int64) {
	ev, ok, err := h.svc.LastDecision(ctx, chatID)
	if err != nil {
		h.fail(ctx, log, chatID, err)
		return
	}
	if !ok {
		h.reply(ctx, log, chatID, textNoDecisions, nil)
		return
	}
	tz, _ := h.svc.Timezone(ctx, chatID)
	h.reply(ctx, log, chatID, whyText(ev, tz), nil)
}

// onConfirm — «Подтвердить»: выполнить подготовленное напоминание.
func (h *Handler) onConfirm(ctx context.Context, log *slog.Logger, reqID string, cq *models.CallbackQuery, actionID string) {
	ctx, finishTrace := h.svc.StartTrace(ctx, cq.From.ID, reqID, "confirm_reminder")
	delivered := false
	defer func() { finishTrace(delivered) }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := h.svc.ConfirmReminder(ctx, cq.From.ID, actionID, reqID)
	if err != nil {
		text := confirmErrorText(err)
		log.Info("подтверждение не выполнено", "reason", err.Error())
		h.answer(ctx, log, cq.ID, "Не выполнено")
		h.reply(ctx, log, cq.From.ID, text, nil)
		return
	}
	h.answer(ctx, log, cq.ID, "Готово")
	delivered = h.reply(ctx, log, cq.From.ID, reminderCreatedText(r), nil)
}

// onCancel — «Отменить».
func (h *Handler) onCancel(ctx context.Context, log *slog.Logger, cq *models.CallbackQuery, actionID string) {
	if err := h.svc.CancelReminder(ctx, cq.From.ID, actionID); err != nil {
		h.answer(ctx, log, cq.ID, "Не выполнено")
		h.reply(ctx, log, cq.From.ID, confirmErrorText(err), nil)
		return
	}
	h.answer(ctx, log, cq.ID, "Отменено")
	h.reply(ctx, log, cq.From.ID, textReminderCancelled, nil)
}

// confirmButtons — кнопки под подготовленным напоминанием.
func confirmButtons(actionID string) [][]Button {
	return [][]Button{{
		{Text: "Подтвердить", Data: confirmPrefix + actionID},
		{Text: "Отменить", Data: cancelPrefix + actionID},
	}}
}

// confirmErrorText — почему подтвердить/отменить не получилось.
func confirmErrorText(err error) string {
	var st *domain.ActionStateError
	if errors.As(err, &st) {
		return actionStateText(st)
	}
	var rf *assistant.ReminderFailedError
	if errors.As(err, &rf) {
		return textReminderFailed
	}
	return textInternalError
}
