package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestResumeSupervisorRowsKeepsOnlyCompletedCases(t *testing.T) {
	ds := Dataset{Cases: []Case{
		{ID: "one", Query: "Какие пары?", Expected: "schedule"},
		{ID: "two", Query: "Какая погода?", Expected: "lifestyle"},
	}}
	ds.Context.Now, ds.Context.Timezone = "2026-10-12T09:00:00+03:00", "Europe/Moscow"
	const model, set = "test-model", "test-set"
	path := filepath.Join(t.TempDir(), "partial")
	confidence := 0.9
	rows := []supervisorRow{
		{ID: "one", Query: ds.Cases[0].Query, Expected: "schedule", Actual: "schedule", Confidence: &confidence},
		{ID: "two", Query: ds.Cases[1].Query, Expected: "lifestyle", Actual: "error", ErrorCode: "rate_limit"},
	}
	report := supervisorReport(rows, model, set, ds.Context.Now, ds.Context.Timezone, 0)
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".json", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".md", []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := resumeSupervisorRows(path+".json", model, set, ds, 0)

	if err != nil || len(saved) != 1 || saved["one"].Actual != "schedule" {
		t.Fatalf("resume: %+v %v", saved, err)
	}
	if _, err := resumeSupervisorRows(path+".json", "other-model", set, ds, 0); err == nil {
		t.Fatal("разрешено смешивание моделей")
	}
	ds.Cases[0].Query = "Изменённый запрос"
	if _, err := resumeSupervisorRows(path+".json", model, set, ds, 0); err == nil {
		t.Fatal("разрешено переиспользовать изменённый вопрос")
	}
}
