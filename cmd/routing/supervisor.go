package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/timeutil"
	"itmo-tg-ai/internal/trace"
)

type supervisorRow struct {
	ID           string   `json:"id"`
	Query        string   `json:"query"`
	Expected     string   `json:"expected"`
	Actual       string   `json:"actual"`
	Confidence   *float64 `json:"confidence"`
	Tools        []string `json:"used_tools"`
	InputTokens  int      `json:"input_tokens,omitempty"`
	OutputTokens int      `json:"output_tokens,omitempty"`
	DurationMS   int64    `json:"duration_ms"`
	ErrorCode    string   `json:"error_code,omitempty"`
}

var validLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,40}$`)

func runSupervisor(envFile, setPath, outDir, label, only, resume string, temperature float64, pause time.Duration) error {
	if !validLabel.MatchString(label) {
		return fmt.Errorf("некорректная метка прогона")
	}
	ds, err := loadSupervisorDataset(setPath)
	if err != nil {
		return err
	}
	now, err := time.Parse(time.RFC3339, ds.Context.Now)
	if err != nil {
		return err
	}
	if _, err := timeutil.LoadZone(ds.Context.Timezone); err != nil {
		return err
	}
	if only != "" {
		ds.Cases = filter(ds.Cases, only)
		if len(ds.Cases) == 0 {
			return fmt.Errorf("в наборе нет case %q", only)
		}
	}
	_, client, err := routingModel(envFile)
	if err != nil {
		return err
	}
	saved, err := resumeSupervisorRows(resume, client.Model(), setPath, ds, temperature)
	if err != nil {
		return err
	}
	tools, err := experimentTools(now)
	if err != nil {
		return err
	}
	defer tools.Close()

	var rows []supervisorRow
	sent := false
	rateLimited := false
	for i, example := range ds.Cases {
		if previous, ok := saved[example.ID]; ok {
			rows = append(rows, previous)
			continue
		}
		if rateLimited {
			rows = append(rows, supervisorRow{ID: example.ID, Query: example.Query, Expected: example.Expected,
				Actual: "error", ErrorCode: "not_run_after_rate_limit"})
			continue
		}
		if sent {
			time.Sleep(pause)
		}
		fmt.Fprintf(os.Stderr, "[%d/%d] %s…\n", i+1, len(ds.Cases), example.ID)
		row := runSupervisorCase(client, tools, ds.Context.Timezone, ds.Context.City, now, temperature, example)
		rows = append(rows, row)
		sent, rateLimited = true, row.ErrorCode == "rate_limit"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	base := filepath.Join(outDir, "lab3-routing-"+label+"-"+time.Now().Format("20060102-150405"))
	raw, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(base+".json", raw, 0o644); err != nil {
		return err
	}
	rep := supervisorReport(rows, client.Model(), setPath, ds.Context.Now, ds.Context.Timezone, temperature)
	if err := os.WriteFile(base+".md", []byte(rep), 0o644); err != nil {
		return err
	}
	fmt.Println("Результаты:", base+".md")
	return nil
}

func resumeSupervisorRows(path, model, setPath string, ds Dataset, temperature float64) (map[string]supervisorRow, error) {
	saved := make(map[string]supervisorRow)
	if path == "" {
		return saved, nil
	}
	if filepath.Ext(path) != ".json" {
		return nil, fmt.Errorf("для продолжения нужен JSON прогона ЛР3")
	}
	summary, err := os.ReadFile(strings.TrimSuffix(path, ".json") + ".md")
	if err != nil {
		return nil, err
	}
	settings := fmt.Sprintf("Модель — %s. Набор — %s.\nВремя — %s (%s). Router temperature=0, специалисты temperature=%.1f.",
		model, setPath, ds.Context.Now, ds.Context.Timezone, temperature)
	if !strings.Contains(string(summary), settings) {
		return nil, fmt.Errorf("модель, набор или настройки отличаются от предыдущего прогона")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rows []supervisorRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	cases := make(map[string]Case, len(ds.Cases))
	for _, c := range ds.Cases {
		cases[c.ID] = c
	}
	for _, row := range rows {
		c, ok := cases[row.ID]
		if !ok {
			continue
		}
		if c.Query != row.Query || c.Expected != row.Expected {
			return nil, fmt.Errorf("запрос %s изменился после предыдущего прогона", row.ID)
		}
		if row.ErrorCode == "" && row.Actual != "" && row.Actual != "error" && row.Confidence != nil {
			saved[row.ID] = row
		}
	}
	return saved, nil
}

// The distributed set may use expected_target instead of the earlier expected_action.
func loadSupervisorDataset(path string) (Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Dataset{}, err
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return ds, err
	}
	var aliases struct {
		Cases []struct {
			Target string `json:"expected_target"`
			Route  string `json:"expected_route"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &aliases); err != nil {
		return ds, err
	}
	if len(ds.Cases) == 0 || ds.Context.Now == "" || ds.Context.Timezone == "" {
		return ds, fmt.Errorf("в наборе нужны cases и evaluation_context с now и timezone")
	}
	seen := map[string]bool{}
	for i, c := range ds.Cases {
		if c.Expected == "" {
			c.Expected = aliases.Cases[i].Target
		}
		if c.Expected == "" {
			c.Expected = aliases.Cases[i].Route
		}
		switch assistant.Target(c.Expected) {
		case assistant.Schedule, assistant.Knowledge, assistant.Lifestyle, assistant.Clarify:
		default:
			return ds, fmt.Errorf("некорректная ожидаемая специализация в %q", c.ID)
		}
		if c.ID == "" || c.Query == "" || seen[c.ID] {
			return ds, fmt.Errorf("запрос требует уникальных ID и непустого текста")
		}
		seen[c.ID] = true
		ds.Cases[i] = c
	}
	return ds, nil
}

func experimentTools(now time.Time) (*mcpclient.Client, error) {
	sched, err := mcpserver.LoadSchedule("data/schedule.json")
	if err != nil {
		return nil, err
	}
	dial := func() (mcp.Transport, error) {
		srv, err := mcpserver.New(mcpserver.Deps{Weather: fixtureWeather{}, Schedule: sched, Materials: true,
			Now: func() time.Time { return now }})
		if err != nil {
			return nil, err
		}
		st, ct := mcp.NewInMemoryTransports()
		_, err = srv.Connect(context.Background(), st, nil)
		return ct, err
	}
	c := mcpclient.New(dial, nil)
	if err := c.Connect(context.Background()); err != nil {
		return nil, err
	}
	return c, nil
}

type fixtureWeather struct{}

func (fixtureWeather) FindPlaces(_ context.Context, city string) ([]mcpserver.Place, error) {
	name, country, _ := strings.Cut(city, ",")
	return []mcpserver.Place{{Name: strings.TrimSpace(name), Country: strings.TrimSpace(country), Region: "учебная фикстура"}}, nil
}

func (fixtureWeather) Current(context.Context, mcpserver.Place) (mcpserver.Weather, error) {
	return mcpserver.Weather{TemperatureC: 8, WeatherCode: 3, WindSpeed: 3, ObservedAt: time.Unix(0, 0), Timezone: "UTC"}, nil
}

type fixtureCity string

func (city fixtureCity) NotificationSettings(_ context.Context, actor int64) (domain.NotificationSettings, error) {
	settings := domain.NotificationSettings{ActorID: actor}
	if name, country, _ := strings.Cut(string(city), ","); strings.TrimSpace(name) != "" {
		settings.City = &domain.City{Name: strings.TrimSpace(name), Country: strings.TrimSpace(country)}
	}
	return settings, nil
}

func runSupervisorCase(client llm.Completer, tools assistant.Toolbox, zone, city string, now time.Time, temperature float64, c Case) supervisorRow {
	clock := func() time.Time { return now }
	store := assistanttest.NewMemStore()
	service := assistant.NewService(store, client, assistant.Limits{MaxMessages: 20, MaxChars: 16000}, nil)
	_ = service.EnableAgent(assistant.AgentOptions{Store: assistanttest.NewAgentMem(clock), Tools: tools,
		CitySettings: fixtureCity(city), DefaultZone: zone, Now: clock})
	service.EnableSupervisor(nil)
	ctx := trace.Start(context.Background(), 1, trace.NewID())
	_ = store.SetTemperature(ctx, 1, temperature)
	_, _ = service.SetTimezone(ctx, 1, zone)
	started := time.Now()
	_, err := service.AskUpdate(ctx, 1, 1, c.Query, "eval-"+c.ID)
	row := supervisorRow{ID: c.ID, Query: c.Query, Expected: c.Expected, DurationMS: time.Since(started).Milliseconds(), Tools: []string{}}
	for _, event := range trace.Snapshot(ctx).Spans {
		if event.Operation == "route" {
			row.Actual, row.Confidence, row.ErrorCode = event.Route, event.Confidence, event.Code
		}
		if event.Operation == "mcp" && event.Tool != "" {
			row.Tools = append(row.Tools, event.Tool)
		}
		if event.Operation == "llm" {
			row.InputTokens += event.InputTokens
			row.OutputTokens += event.OutputTokens
			if event.Code != "" {
				row.ErrorCode = event.Code
			}
		}
	}
	if err != nil && row.ErrorCode == "" {
		row.ErrorCode = "agent_error"
	}
	if row.Actual == "" {
		row.Actual = "error"
	}
	return row
}

func supervisorReport(rows []supervisorRow, model, set, now, zone string, temperature float64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Эксперимент по маршрутизации ЛР3\n\nМодель — %s. Набор — %s.\nВремя — %s (%s). Router temperature=0, специалисты temperature=%.1f.\n\n", model, set, now, zone, temperature)
	b.WriteString("| ID | Запрос | Ожидание | Факт | Confidence | MCP | мс | Вход / выход | Код |\n|---|---|---|---|---:|---|---:|---:|---|\n")
	right := 0
	escape := strings.NewReplacer("|", "\\|", "\n", " ")
	for _, row := range rows {
		if row.Actual == row.Expected {
			right++
		}
		confidence := "—"
		if row.Confidence != nil {
			confidence = fmt.Sprintf("%.2f", *row.Confidence)
		}
		tokens := "—"
		if row.InputTokens != 0 || row.OutputTokens != 0 {
			tokens = fmt.Sprintf("%d / %d", row.InputTokens, row.OutputTokens)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %d | %s | %s |\n",
			escape.Replace(row.ID), escape.Replace(row.Query), row.Expected, row.Actual, confidence, strings.Join(row.Tools, ", "), row.DurationMS, tokens, row.ErrorCode)
	}
	fmt.Fprintf(&b, "\nТочность на этом прогоне — **%d/%d (%.1f%%)**.\n", right, len(rows), 100*float64(right)/float64(len(rows)))
	if len(rows) == 15 {
		fmt.Fprintf(&b, "Целевой порог — 12/15. Достигнут — %t.\n", right >= 12)
	}
	return b.String()
}
