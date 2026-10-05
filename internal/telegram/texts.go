package telegram

import (
	"errors"
	"fmt"
	"strings"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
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
