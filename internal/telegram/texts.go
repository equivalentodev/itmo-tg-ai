package telegram

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/modes"
)

// Все сообщения пользователю в одном месте и в одном тоне.
// Тесты проверяют эти тексты дословно — при изменении поправьте и тесты.
const (
	textUnknownCommand = "Неизвестная команда. Список команд — /start."
	textOnlyText       = "Я понимаю только текстовые сообщения."
	textTruncated      = "\n\n[Ответ обрезан по лимиту длины. Напишите «продолжи» или сузьте вопрос.]"
	textInternalError  = "Не получилось обработать запрос. Попробуйте ещё раз чуть позже."
	textBadTemperature = "Недопустимое значение temperature. Выберите 0.0, 0.3, 0.7 или 1.0."
)

// startText — ответ на /start: что умеет бот, список режимов и активный режим.
// Режимы перечисляются из modes.All(), поэтому новый режим появится здесь сам.
func startText(active modes.Mode) string {
	var b strings.Builder
	b.WriteString("Привет! Я AI-ассистент студента: отвечаю с помощью языковой модели и помню контекст диалога.\n\nРежимы:\n")
	for _, m := range modes.All() {
		fmt.Fprintf(&b, "/%s — %s\n", m.ID, m.Description)
	}
	b.WriteString("\nНастройки:\n")
	b.WriteString("/settings — режим, модель и temperature\n")
	b.WriteString("/reset — очистить историю диалога\n\n")
	b.WriteString("Агент (погода, расписание, напоминания):\n")
	b.WriteString("/tools — какие действия доступны через MCP\n")
	b.WriteString("/timezone — часовой пояс для напоминаний\n")
	b.WriteString("/why — почему агент выбрал последнее действие\n\n")
	b.WriteString("/city — город для сводки · /briefing_on и /briefing_off — согласие\n")
	b.WriteString("/notifications — настройки уведомлений · /trace last — диагностика\n\n")
	fmt.Fprintf(&b, "Активный режим — «%s». Просто напишите сообщение.", active.Title)
	return b.String()
}

// settingsText — ответ на /settings без аргументов.
func settingsText(st domain.Settings, mode modes.Mode, model string) string {
	return fmt.Sprintf("Текущие настройки:\nРежим: %s (/%s)\nМодель: %s\nTemperature: %s\n\n"+
		"Выберите temperature кнопкой ниже или командой /settings 0.3.",
		mode.Title, mode.ID, model, domain.FormatTemperature(st.Temperature))
}

// temperatureSetText — подтверждение новой temperature.
func temperatureSetText(t float64) string {
	return fmt.Sprintf("Temperature: %s. Применится со следующего запроса.", domain.FormatTemperature(t))
}

// resetText — подтверждение /reset.
func resetText(st domain.Settings, mode modes.Mode) string {
	return fmt.Sprintf("История диалога очищена. Режим «%s» и temperature %s сохранены.",
		mode.Title, domain.FormatTemperature(st.Temperature))
}

// errorText переводит ошибку в короткое сообщение без технических деталей.
// Подробности (HTTP-статус, причина) остаются только в логе.
func errorText(err error) string {
	// Слишком длинное сообщение — подсказываем допустимую длину.
	var tooLong *assistant.InputTooLongError
	if errors.As(err, &tooLong) {
		return fmt.Sprintf("Сообщение слишком длинное: в этом режиме можно отправить до %d символов. Сократите текст.",
			tooLong.MaxChars)
	}
	// Не ошибка модели (например, БД) — общий текст.
	var llmErr *llm.Error
	if !errors.As(err, &llmErr) {
		return textInternalError
	}
	// Ошибка модели — текст по её классу.
	switch llmErr.Kind {
	case llm.ErrTimeout:
		return "Модель не ответила вовремя. Попробуйте ещё раз чуть позже."
	case llm.ErrRateLimit:
		return "Слишком много запросов к модели. Подождите минуту и повторите."
	case llm.ErrUnavailable:
		return "Сервис языковой модели сейчас недоступен. Попробуйте позже."
	case llm.ErrConfig:
		return "Не удалось обратиться к модели из-за ошибки настройки. Сообщите администратору бота."
	case llm.ErrEmpty, llm.ErrBadResponse:
		return "Модель вернула пустой или некорректный ответ. Попробуйте переформулировать запрос."
	default:
		return textInternalError
	}
}

// ---- ЛР2 ----

const (
	textToolsUnavailable  = "Инструменты сейчас недоступны: MCP-сервер не отвечает. Обычные вопросы по-прежнему работают."
	textBadTimezone       = "Неизвестный часовой пояс. Укажите имя из базы IANA в формате Регион/Город, например /timezone Europe/Moscow или /timezone Asia/Yekaterinburg."
	textNoDecisions       = "Запросов к агенту ещё не было. Напишите, например: «Какая погода в Казани?»."
	textReminderCancelled = "Напоминание отменено. Ничего не создано."
	textReminderFailed    = "Не удалось создать напоминание: сервис напоминаний сейчас недоступен. Напоминание не создано — нажмите «Подтвердить» ещё раз чуть позже."
)

// toolsText — ответ на /tools. Список и пометки пришли от MCP-сервера.
func toolsText(tools []mcpclient.ToolInfo) string {
	var b strings.Builder
	b.WriteString("Доступные инструменты:\n")
	for _, t := range tools {
		kind := "чтение"
		if !t.ReadOnly {
			kind = "изменение, нужно подтверждение"
		}
		title := t.Title
		if title == "" {
			title = t.Description
		}
		r := []rune(title)
		if len(r) > 0 {
			r[0] = unicode.ToLower(r[0]) // первая буква строчная: «текущая погода»
		}
		fmt.Fprintf(&b, "• %s — %s (%s)\n", t.Name, string(r), kind)
	}
	b.WriteString("\nПросто напишите запрос: «погода в Казани», «пары завтра», «напомни в пятницу в 10:00 сдать лабу».")
	return b.String()
}

func timezoneShowText(tz string, now time.Time) string {
	if tz == "" {
		return "Часовой пояс не задан. Задайте его, чтобы создавать напоминания: /timezone Europe/Moscow"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "Часовой пояс: " + tz
	}
	return fmt.Sprintf("Часовой пояс: %s\nСейчас там: %s", tz, now.In(loc).Format("02.01.2006 15:04 (UTC-07:00)"))
}

func timezoneSetText(loc *time.Location, now time.Time) string {
	return fmt.Sprintf("Часовой пояс сохранён: %s\nСейчас там: %s\nЕсли время неверное, укажите другую зону.",
		loc, now.In(loc).Format("02.01.2006 15:04 (UTC-07:00)"))
}

// whyText — /why. Только безопасные поля аудита: без ID, промптов и истории.
func whyText(e domain.AuditEvent, tz string) string {
	at := e.At
	zone := "UTC"
	if loc, err := time.LoadLocation(tz); tz != "" && err == nil {
		at, zone = at.In(loc), tz
	} else {
		at = at.UTC()
	}
	action := map[domain.AgentAction]string{
		domain.AgentRespond:  "ответ без инструмента",
		domain.AgentClarify:  "уточнение у пользователя",
		domain.AgentCallTool: "вызов инструмента",
		domain.AgentLimit:    "остановка: превышен лимит шагов",
		domain.AgentError:    "ошибка обработки",
	}[e.Action]
	if e.Tool != "" {
		action += " " + e.Tool
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Последний запрос: %s (%s)\nДействие: %s\n", at.Format("02.01.2006 15:04"), zone, action)
	if e.ArgsSummary != "" {
		fmt.Fprintf(&b, "Аргументы: %s\n", e.ArgsSummary)
	}
	fmt.Fprintf(&b, "Проверка: %s\nВыполнение: %s\n", e.Validation, e.Execution)
	if e.Reason != "" {
		fmt.Fprintf(&b, "Причина: %s\n", e.Reason)
	}
	fmt.Fprintf(&b, "Длительность: %d мс", e.Duration.Milliseconds())
	return b.String()
}

func reminderCreatedText(r domain.Reminder) string {
	prefix := "Напоминание создано"
	if !r.Created {
		prefix = "Напоминание уже было создано"
	}
	return fmt.Sprintf("%s: №%d\n%s\n%s (%s, UTC%s)",
		prefix, r.ID, r.Text, r.RemindAt.Format("02.01.2006 15:04"), r.Timezone, r.RemindAt.Format("-07:00"))
}

func actionStateText(e *domain.ActionStateError) string {
	switch e.Status {
	case domain.ActionDone:
		return fmt.Sprintf("Это напоминание уже создано (№%d). Повторно не создаю.", e.ReminderID)
	case domain.ActionExecuting:
		return "Напоминание уже создаётся. Подождите пару секунд."
	case domain.ActionExpired:
		return "Подтверждение истекло (действует 5 минут). Напишите запрос на напоминание ещё раз."
	case domain.ActionCancelled:
		return "Это напоминание уже отменено."
	case domain.ActionSuperseded:
		return "Это подтверждение устарело: вы подготовили другое напоминание. Используйте кнопки под последним сообщением."
	default:
		return "Действие не найдено."
	}
}
