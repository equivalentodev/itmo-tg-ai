package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/modes"
)

// Dataset — набор запросов эксперимента из JSON-файла
// (docs/evaluation/lab1-temperature.json).
type Dataset struct {
	Version     int      `json:"version"`
	Description string   `json:"description"`
	Defaults    Defaults `json:"defaults"` // значения для случаев, где поле не задано
	Cases       []Case   `json:"cases"`
}

// Defaults — общие параметры для всех случаев.
type Defaults struct {
	Mode         string    `json:"mode"`
	Temperatures []float64 `json:"temperatures"`
	Runs         int       `json:"runs"`
}

// Case — один запрос эксперимента. Пустые поля берутся из Defaults.
type Case struct {
	ID      string `json:"id"`      // короткое имя, по нему можно запустить только этот случай
	Purpose string `json:"purpose"` // зачем этот случай (попадает в отчёт)
	Prompt  string `json:"prompt"`  // текст, который отправляется модели как сообщение пользователя
	// Criteria — признаки хорошего ответа. Методичка требует сформулировать их
	// до эксперимента; в отчёт они попадают списком для ручной проверки.
	Criteria []string `json:"criteria"`
	// Mode — режим, чья инструкция и few-shot-примеры отправляются модели.
	Mode string `json:"mode,omitempty"`
	// SystemFile — заменить инструкцию режима текстом из файла (сравнение промптов).
	SystemFile   string    `json:"system_file,omitempty"`
	Temperatures []float64 `json:"temperatures,omitempty"`
	Runs         int       `json:"runs,omitempty"`
}

// LoadDataset читает JSON, подставляет значения по умолчанию и проверяет набор.
// Ошибка в файле обнаруживается до первого (платного) запроса к модели.
func LoadDataset(path string) (Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Dataset{}, fmt.Errorf("набор запросов: %w", err)
	}
	var ds Dataset
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Опечатка в имени поля ("temperture") — ошибка, а не молча проигнорированное поле.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ds); err != nil {
		return Dataset{}, fmt.Errorf("%s: некорректный JSON: %w", path, err)
	}
	if ds.Version != 1 {
		return Dataset{}, fmt.Errorf("%s: поддерживается version 1, указано %d", path, ds.Version)
	}
	if len(ds.Cases) == 0 {
		return Dataset{}, fmt.Errorf("%s: список cases пуст", path)
	}

	seen := map[string]bool{}
	for i := range ds.Cases {
		c := &ds.Cases[i]
		// Подставляем значения по умолчанию.
		if c.Mode == "" {
			c.Mode = ds.Defaults.Mode
		}
		if len(c.Temperatures) == 0 {
			c.Temperatures = ds.Defaults.Temperatures
		}
		if c.Runs == 0 {
			c.Runs = ds.Defaults.Runs
		}
		// Проверяем каждое поле; в сообщении — id случая, чтобы было понятно, где ошибка.
		where := fmt.Sprintf("%s: case %q", path, c.ID)
		switch {
		case c.ID == "":
			return Dataset{}, fmt.Errorf("%s: у case №%d нет id", path, i+1)
		case seen[c.ID]:
			return Dataset{}, fmt.Errorf("%s: повторяется id", where)
		case strings.TrimSpace(c.Prompt) == "":
			return Dataset{}, fmt.Errorf("%s: пустой prompt", where)
		case c.Runs < 1 || c.Runs > 10:
			return Dataset{}, fmt.Errorf("%s: runs должно быть от 1 до 10", where)
		case len(c.Temperatures) == 0:
			return Dataset{}, fmt.Errorf("%s: не заданы temperatures", where)
		}
		seen[c.ID] = true
		if _, ok := modes.Get(c.Mode); !ok {
			return Dataset{}, fmt.Errorf("%s: неизвестный режим %q", where, c.Mode)
		}
		// Только значения, которые доступны и пользователю бота в /settings.
		for _, t := range c.Temperatures {
			if !slices.Contains(domain.AllowedTemperatures, t) {
				return Dataset{}, fmt.Errorf("%s: temperature %v не из списка 0.0, 0.3, 0.7, 1.0", where, t)
			}
		}
	}
	return ds, nil
}

// TotalRequests — сколько запросов к модели потребует набор (важно для лимита
// бесплатных запросов в день).
func (ds Dataset) TotalRequests() int {
	n := 0
	for _, c := range ds.Cases {
		n += len(c.Temperatures) * c.Runs
	}
	return n
}
