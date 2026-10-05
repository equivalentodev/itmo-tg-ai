// Package domain содержит общие типы, которыми обмениваются слои приложения.
//
// Пакет ни от кого не зависит, поэтому его могут импортировать все остальные
// (telegram, assistant, llm, storage) без циклических импортов.
package domain

import "fmt"

// Role — роль сообщения в диалоге с моделью. Отдельный тип (а не string),
// чтобы нельзя было случайно передать сюда произвольную строковую переменную.
type Role string

const (
	RoleSystem    Role = "system"    // инструкция приложения (в историю не сохраняется)
	RoleUser      Role = "user"      // сообщение пользователя
	RoleAssistant Role = "assistant" // ответ модели
)

// Message — одно сообщение диалога: кто сказал и что.
type Message struct {
	Role    Role
	Content string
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
