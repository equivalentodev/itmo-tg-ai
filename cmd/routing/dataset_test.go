package main

import (
	"strings"
	"testing"
	"time"
)

func TestScoreActionsAndArguments(t *testing.T) {
	cases := []struct {
		name     string
		r        Result
		actionOK bool
		argsOK   *bool
	}{
		{"город с другим регистром и точкой", Result{Case: Case{Expected: "get_weather", Args: map[string]any{"city": "Казань"}},
			Actual: "get_weather", Arguments: map[string]any{"city": "казань."}}, true, ptr(true)},
		{"время в UTC вместо зоны пользователя", Result{Case: Case{Expected: "add_reminder",
			Args: map[string]any{"text": "отправить отчёт", "remind_at": "2026-10-13T18:30:00+03:00"}},
			Actual: "add_reminder", Arguments: map[string]any{"text": "Отправить отчёт", "remind_at": "2026-10-13T15:30:00Z"}}, true, ptr(false)},
		{"неверная дата", Result{Case: Case{Expected: "get_schedule", Args: map[string]any{"date": "2026-10-18"}},
			Actual: "get_schedule", Arguments: map[string]any{"date": "2026-10-11"}}, true, ptr(false)},
		{"уточнение вместо напоминания", Result{Case: Case{Expected: "clarify"}, Actual: "add_reminder"}, false, nil},
		{"ответ без инструмента", Result{Case: Case{Expected: "respond"}, Actual: "respond"}, true, nil},
		{"инструмент не вызван", Result{Case: Case{Expected: "get_weather", Args: map[string]any{"city": "Казань"}}, Actual: "respond"}, false, ptr(false)},
	}
	for _, c := range cases {
		Score(&c.r)
		if c.r.ActionOK != c.actionOK || (c.argsOK == nil) != (c.r.ArgsOK == nil) || (c.argsOK != nil && *c.argsOK != *c.r.ArgsOK) {
			t.Errorf("%s: action=%v args=%v (%s)", c.name, c.r.ActionOK, c.r.ArgsOK, c.r.ArgsNote)
		}
	}
}

func TestReportMetricsAndThreshold(t *testing.T) {
	var rs []Result
	for i := 0; i < 9; i++ {
		r := Result{Case: Case{ID: "t", Query: "q", Expected: "get_schedule", Args: map[string]any{"date": "2026-10-12"}},
			Actual: "get_schedule", Arguments: map[string]any{"date": "2026-10-12"}}
		if i == 0 {
			r.Arguments["date"] = "2026-10-13"
		}
		Score(&r)
		rs = append(rs, r)
	}
	for _, a := range []string{"respond", "respond", "clarify"} {
		r := Result{Case: Case{ID: a, Query: "q", Expected: a}, Actual: a}
		Score(&r)
		rs = append(rs, r)
	}

	out := Report(rs, ReportMeta{Label: "v1", Started: time.Now()})

	for _, want := range []string{"routing_accuracy = 12 / 12 = 1.00", "argument_accuracy = 8 / 9 = 0.89", "**порог пройден**", "date: \"2026-10-13\" вместо \"2026-10-12\""} {
		if !strings.Contains(out, want) {
			t.Errorf("в отчёте нет %q:\n%s", want, out)
		}
	}
}

func TestLoadBaseDataset(t *testing.T) {
	ds, err := LoadDataset("../../docs/evaluation/lab2-routing.json")
	if err != nil {
		t.Fatal(err)
	}
	tools := 0
	for _, c := range ds.Cases {
		if isTool(c.Expected) {
			tools++
		}
	}
	if len(ds.Cases) != 12 || tools != 9 || ds.Context.Timezone != "Europe/Moscow" {
		t.Fatalf("случаев %d, с инструментом %d", len(ds.Cases), tools)
	}
}

func ptr(b bool) *bool { return &b }
