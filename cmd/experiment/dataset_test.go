package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSet сохраняет JSON во временный файл и возвращает путь.
func writeSet(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "set.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Настоящий набор из репозитория должен загружаться без ошибок.
func TestRepositoryDatasetIsValid(t *testing.T) {
	ds, err := LoadDataset("../../docs/evaluation/lab1-temperature.json")

	if err != nil {
		t.Fatal(err)
	}
	if ds.Cases[0].ID != "temperature" || ds.Cases[0].Runs*len(ds.Cases[0].Temperatures) != 12 {
		t.Errorf("основной случай должен давать 12 запусков: %+v", ds.Cases[0])
	}
	for _, c := range ds.Cases {
		if c.SystemFile != "" {
			if _, err := os.Stat(filepath.Join("../..", c.SystemFile)); err != nil {
				t.Errorf("case %q: нет файла %s", c.ID, c.SystemFile)
			}
		}
	}
}

func TestLoadDatasetAppliesDefaults(t *testing.T) {
	path := writeSet(t, `{"version":1,
		"defaults":{"mode":"translate","temperatures":[0.0,1.0],"runs":2},
		"cases":[{"id":"a","prompt":"на английский: кот"},
		         {"id":"b","prompt":"x","mode":"review","temperatures":[0.3],"runs":1}]}`)

	ds, err := LoadDataset(path)

	if err != nil {
		t.Fatal(err)
	}
	a, b := ds.Cases[0], ds.Cases[1]
	if a.Mode != "translate" || len(a.Temperatures) != 2 || a.Runs != 2 {
		t.Errorf("значения по умолчанию не подставлены: %+v", a)
	}
	if b.Mode != "review" || b.Runs != 1 {
		t.Errorf("значения случая перезаписаны: %+v", b)
	}
	if got := ds.TotalRequests(); got != 5 {
		t.Errorf("TotalRequests = %d, want 5", got)
	}
}

func TestLoadDatasetRejectsInvalidSets(t *testing.T) {
	const ok = `"defaults":{"mode":"study","temperatures":[0.7],"runs":1}`
	tests := []struct {
		name, body, wantErr string
	}{
		{"опечатка в поле", `{"version":1,` + ok + `,"cases":[{"id":"a","promt":"x"}]}`, "unknown field"},
		{"пустой prompt", `{"version":1,` + ok + `,"cases":[{"id":"a","prompt":" "}]}`, "пустой prompt"},
		{"нет id", `{"version":1,` + ok + `,"cases":[{"prompt":"x"}]}`, "нет id"},
		{"повтор id", `{"version":1,` + ok + `,"cases":[{"id":"a","prompt":"x"},{"id":"a","prompt":"y"}]}`, "повторяется"},
		{"недопустимая temperature", `{"version":1,` + ok + `,"cases":[{"id":"a","prompt":"x","temperatures":[0.5]}]}`, "0.5"},
		{"неизвестный режим", `{"version":1,` + ok + `,"cases":[{"id":"a","prompt":"x","mode":"poet"}]}`, "poet"},
		{"слишком много запусков", `{"version":1,` + ok + `,"cases":[{"id":"a","prompt":"x","runs":50}]}`, "runs"},
		{"нет случаев", `{"version":1,` + ok + `,"cases":[]}`, "пуст"},
		{"другая версия", `{"version":2,` + ok + `,"cases":[{"id":"a","prompt":"x"}]}`, "version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadDataset(writeSet(t, tt.body))

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want содержит %q", err, tt.wantErr)
			}
		})
	}
}
