package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Dataset — формат docs/evaluation/lab2-routing.json.
type Dataset struct {
	Version int `json:"version"`
	Context struct {
		Now      string `json:"now"`
		Timezone string `json:"timezone"`
		City     string `json:"city"`
	} `json:"evaluation_context"`
	Cases []Case `json:"cases"`
}

// Case — один запрос и ожидаемое решение.
type Case struct {
	ID       string         `json:"id"`
	Query    string         `json:"query"`
	Expected string         `json:"expected_action"`
	Args     map[string]any `json:"expected_arguments"`
}

// Result — фактическое решение и оценка.
type Result struct {
	Case      Case           `json:"case"`
	Actual    string         `json:"actual_action"`
	Arguments map[string]any `json:"actual_arguments"`
	Error     string         `json:"error,omitempty"`
	ActionOK  bool           `json:"action_ok"`
	ArgsOK    *bool          `json:"arguments_ok,omitempty"` // nil — инструмент не ожидался
	ArgsNote  string         `json:"arguments_note,omitempty"`
}

// LoadDataset читает и проверяет набор целиком до обращения к модели.
func LoadDataset(path string) (Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Dataset{}, err
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return Dataset{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(ds.Cases) == 0 || ds.Context.Now == "" || ds.Context.Timezone == "" {
		return Dataset{}, fmt.Errorf("%s: нужны evaluation_context и cases", path)
	}
	for _, c := range ds.Cases {
		if c.ID == "" || c.Query == "" || c.Expected == "" {
			return Dataset{}, fmt.Errorf("%s: у каждого случая нужны id, query, expected_action", path)
		}
	}
	return ds, nil
}

// isTool — ожидается вызов инструмента (а не respond/clarify).
func isTool(action string) bool { return action != "respond" && action != "clarify" }

// Score сравнивает действие и обязательные аргументы.
//   - city и text — без учёта регистра, крайних пробелов, ё/е и точки в конце;
//   - date — точное совпадение;
//   - remind_at — тот же момент времени и то же смещение (зона пользователя).
func Score(r *Result) {
	r.ActionOK = r.Actual == r.Case.Expected
	if !isTool(r.Case.Expected) {
		return
	}
	ok := r.ActionOK
	var notes []string
	if !r.ActionOK {
		notes = append(notes, "действие неверно")
	}
	for k, want := range r.Case.Args {
		got, present := r.Arguments[k]
		ws, _ := want.(string)
		gs, _ := got.(string)
		match := present && argEqual(k, ws, gs)
		if !match {
			ok = false
			notes = append(notes, fmt.Sprintf("%s: %q вместо %q", k, gs, ws))
		}
	}
	r.ArgsOK, r.ArgsNote = &ok, strings.Join(notes, "; ")
}

func argEqual(key, want, got string) bool {
	switch key {
	case "remind_at":
		w, err1 := time.Parse(time.RFC3339, want)
		g, err2 := time.Parse(time.RFC3339, got)
		if err1 != nil || err2 != nil {
			return false
		}
		_, wo := w.Zone()
		_, gotOff := g.Zone()
		return w.Equal(g) && wo == gotOff
	case "date":
		return want == strings.TrimSpace(got)
	default:
		return norm(want) == norm(got)
	}
}

func norm(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".!")
	return strings.ReplaceAll(s, "ё", "е")
}

// ReportMeta — условия эксперимента для шапки отчёта.
type ReportMeta struct {
	Model, BaseURL, Label, Set, Now, Timezone string
	Temperature                               float64
	Started                                   time.Time
}

// Report — Markdown-таблица и метрики.
func Report(results []Result, m ReportMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Эксперимент ЛР2: маршрутизация (%s)\n\n", m.Label)
	fmt.Fprintf(&b, "- Дата прогона: %s\n- Модель: %s\n- API: %s\n- Набор: %s\n", m.Started.Format("2006-01-02 15:04 MST"), m.Model, m.BaseURL, m.Set)
	fmt.Fprintf(&b, "- Время эксперимента: %s, зона пользователя %s\n", m.Now, m.Timezone)
	fmt.Fprintf(&b, "- temperature=%.1f, режим /study, история пуста, оценивается первое решение модели (нативный tool calling)\n\n", m.Temperature)
	b.WriteString("| № | Запрос | Ожидаемое действие | Фактическое действие | Аргументы корректны | Результат |\n")
	b.WriteString("|---:|---|---|---|---|---|\n")

	actions, toolCases, argsOK := 0, 0, 0
	for i, r := range results {
		if r.ActionOK {
			actions++
		}
		argsCol := "—"
		if r.ArgsOK != nil {
			toolCases++
			argsCol = "нет"
			if *r.ArgsOK {
				argsOK++
				argsCol = "да"
			}
		}
		verdict := "✓"
		if !r.ActionOK || (r.ArgsOK != nil && !*r.ArgsOK) {
			verdict = "✗"
		}
		actual := r.Actual
		if len(r.Arguments) > 0 {
			raw, _ := json.Marshal(r.Arguments)
			actual += " " + "`" + string(raw) + "`"
		}
		if r.Error != "" {
			actual += " (" + r.Error + ")"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s | %s |\n", i+1, r.Case.Query, r.Case.Expected, actual, argsCol, verdict)
	}
	routing := float64(actions) / float64(max(len(results), 1))
	argAcc := float64(argsOK) / float64(max(toolCases, 1))
	fmt.Fprintf(&b, "\n## Метрики\n\n- routing_accuracy = %d / %d = %.2f (порог ≥ 10/12)\n", actions, len(results), routing)
	fmt.Fprintf(&b, "- argument_accuracy = %d / %d = %.2f (порог ≥ 8/9)\n", argsOK, toolCases, argAcc)
	pass := actions >= 10 && argsOK >= 8 && len(results) == 12 && toolCases == 9
	fmt.Fprintf(&b, "- Итог: %s\n", map[bool]string{true: "**порог пройден**", false: "порог не пройден (или прогон неполный)"}[pass])

	b.WriteString("\n## Ошибочные случаи\n\n")
	any := false
	for _, r := range results {
		if r.ActionOK && (r.ArgsOK == nil || *r.ArgsOK) {
			continue
		}
		any = true
		note := r.ArgsNote
		if note == "" {
			note = fmt.Sprintf("ожидалось %s, получено %s", r.Case.Expected, r.Actual)
		}
		fmt.Fprintf(&b, "- `%s`: %s. Причина: _заполнить (неясное описание инструмента / неоднозначный запрос / ошибка извлечения аргумента / недостаточная валидация)_\n", r.Case.ID, note)
	}
	if !any {
		b.WriteString("Нет.\n")
	}
	return b.String()
}
