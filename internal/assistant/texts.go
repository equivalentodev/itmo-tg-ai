package assistant

import (
	"crypto/rand"
	"fmt"
	"time"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/timeutil"
)

// Тексты, которые формирует агент (ЛР2). Тесты проверяют их дословно.
const (
	TextToolsUnavailable   = "Инструменты сейчас недоступны: погоду, расписание и напоминания получить не получится. Попробуйте позже."
	TextWeatherUnavailable = "Погодный сервис сейчас недоступен. Попробуйте позже."
	TextCityNotFound       = "Не нашёл населённый пункт «%s». Проверьте название или добавьте страну через запятую."
	TextToolBadResult      = "Инструмент вернул некорректный ответ. Попробуйте позже."
	TextBadToolArgs        = "Не удалось разобрать параметры запроса. Уточните, пожалуйста, что нужно."
	TextAgentLimit         = "Не удалось выполнить запрос за допустимое число шагов. Попробуйте сформулировать его проще."
	TextNeedTimezone       = "Сначала задайте часовой пояс, чтобы я правильно понял время: например, /timezone Europe/Moscow."
	TextReminderEmpty      = "Не понял, о чём напомнить: текст напоминания пустой. Напишите, например: «Напомни завтра в 18:30 отправить отчёт»."
	TextReminderTooLong    = "Текст напоминания длиннее 500 символов. Сократите его."
	TextReminderPast       = "Это время уже прошло. Укажите будущие дату и время."
	TextReminderBadArgs    = "Не удалось однозначно определить дату и время напоминания. Укажите их ещё раз, например: «завтра в 18:30»."
	TextReminderDST        = "Не могу создать напоминание: %s. Уточните время."
	TextInternal           = "Не получилось обработать запрос. Попробуйте ещё раз чуть позже."
)

// ConfirmText — нормализованные параметры напоминания перед подтверждением.
func ConfirmText(a domain.PendingAction) string {
	at := a.RemindAt
	if loc, err := timeutil.LoadZone(a.Timezone); err == nil {
		at = at.In(loc)
	}
	return fmt.Sprintf("Создать напоминание?\n\nТекст: %s\nДата: %s\nВремя: %s\nЧасовой пояс: %s (UTC%s)\n\n"+
		"Подтвердите в течение %d минут.",
		a.Text, at.Format("02.01.2006"), at.Format("15:04"), a.Timezone, at.Format("-07:00"),
		int(PendingTTL/time.Minute))
}

// newUUID — случайный UUID v4 для подготовленного действия.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
