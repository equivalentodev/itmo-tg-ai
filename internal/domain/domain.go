// Package domain содержит общие типы, которыми обмениваются слои приложения.
//
// Пакет ни от кого не зависит, поэтому его могут импортировать все остальные
// (telegram, assistant, llm, storage) без циклических импортов.
package domain

import (
	"fmt"
	"time"
)

// Role — роль сообщения в диалоге с моделью. Отдельный тип (а не string),
// чтобы нельзя было случайно передать сюда произвольную строковую переменную.
type Role string

const (
	RoleSystem    Role = "system"    // инструкция приложения (в историю не сохраняется)
	RoleUser      Role = "user"      // сообщение пользователя
	RoleAssistant Role = "assistant" // ответ модели
	RoleTool      Role = "tool"      // результат инструмента (ЛР2), в историю не сохраняется
)

// Message — одно сообщение диалога: кто сказал и что.
type Message struct {
	Role    Role
	Content string
	// ToolCalls — вызовы инструментов, которые предложила модель (только у assistant).
	ToolCalls []ToolCall
	// ToolCallID — на какой вызов отвечает это сообщение (только у tool).
	ToolCallID string
}

// ToolCall — структурированный вызов инструмента из ответа модели (tool calling).
// Arguments — JSON-объект в виде строки, как его вернул API; проверяется приложением.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Settings — пользовательские настройки. HistoryEpoch меняется при каждой очистке
// истории и позволяет не сохранить ответ, полученный до очистки.
type Settings struct {
	Mode         string  // активный режим: study, translate, review
	Temperature  float64 // одно из AllowedTemperatures
	HistoryEpoch int64   // «номер поколения» истории, растёт при /reset и смене режима
}

// Значения для пользователя, который пишет боту впервые.
const (
	DefaultMode        = "study"
	DefaultTemperature = 0.7
)

// AllowedTemperatures — значения, которые пользователь может выбрать в /settings.
var AllowedTemperatures = []float64{0.0, 0.3, 0.7, 1.0}

// ParseTemperature принимает только разрешённые значения, «0,7» тоже допустимо.
// Сравнение идёт по строкам ("0.3"), а не по числам, — так нет проблем с
// неточностью float и не проходят варианты вроде "0.30" или "3e-1".
func ParseTemperature(raw string) (float64, bool) {
	for _, t := range AllowedTemperatures {
		s := FormatTemperature(t)
		if raw == s || raw == swapDecimal(s) {
			return t, true
		}
	}
	return 0, false
}

// FormatTemperature печатает значение с одним знаком после точки: 0.7, 1.0.
func FormatTemperature(t float64) string { return fmt.Sprintf("%.1f", t) }

// swapDecimal заменяет десятичную точку на запятую: "0.7" → "0,7".
func swapDecimal(s string) string {
	out := []rune(s)
	for i, r := range out {
		if r == '.' {
			out[i] = ','
		}
	}
	return string(out)
}

// ---- ЛР2: агент, подтверждения, аудит ----

// ActionStatus — состояние подготовленного действия (см. spec.md, раздел 5).
type ActionStatus string

const (
	ActionPending    ActionStatus = "pending"    // ждёт нажатия кнопки
	ActionExecuting  ActionStatus = "executing"  // кнопку нажали, идёт вызов add_reminder
	ActionDone       ActionStatus = "done"       // напоминание создано
	ActionCancelled  ActionStatus = "cancelled"  // пользователь отменил
	ActionExpired    ActionStatus = "expired"    // прошло больше 5 минут
	ActionSuperseded ActionStatus = "superseded" // пользователь подготовил новое действие
)

// PendingAction — напоминание, подготовленное агентом и ждущее подтверждения.
type PendingAction struct {
	ID                 string // UUID; он же ключ идемпотентности add_reminder
	ChatID             int64
	SourceUpdateID     int64 // Telegram update, из которого действие подготовлено
	Text               string
	RemindAt           time.Time
	Timezone           string
	Status             ActionStatus
	ReminderID         int64 // заполнено, когда Status == ActionDone
	ExpiresAt          time.Time
	ScheduleAuthorized bool
}

// ActionStateError — действие нельзя подтвердить или отменить в текущем состоянии.
type ActionStateError struct {
	Status     ActionStatus // текущее состояние; "" — действия нет (или оно чужое)
	ReminderID int64
}

func (e *ActionStateError) Error() string {
	if e.Status == "" {
		return "действие не найдено"
	}
	return "действие в состоянии " + string(e.Status)
}

// Reminder — созданное напоминание (результат add_reminder).
type Reminder struct {
	ID       int64
	ChatID   int64
	Text     string
	RemindAt time.Time
	Timezone string
	Created  bool // false — запись с тем же ключом уже была
}

// AgentAction — какое решение принял агент.
type AgentAction string

const (
	AgentRespond  AgentAction = "respond"   // ответ без инструмента
	AgentClarify  AgentAction = "clarify"   // уточняющий вопрос
	AgentCallTool AgentAction = "call_tool" // вызов (или подготовка) инструмента
	AgentLimit    AgentAction = "limit"     // превышен лимит шагов
	AgentError    AgentAction = "error"     // сбой модели
)

// AuditEvent — запись аудита для /why. Без текста запроса и внутренних ID.
type AuditEvent struct {
	ChatID      int64
	RequestID   string
	At          time.Time
	Action      AgentAction
	Tool        string // имя инструмента, если выбирался
	ArgsSummary string // безопасное резюме аргументов
	Validation  string // passed / failed: <причина> / —
	Execution   string // success / pending_confirmation / failed: <код> / —
	Reason      string // краткое объяснение выбора
	Duration    time.Duration
}
