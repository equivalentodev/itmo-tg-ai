// Команда routing — эксперимент ЛР2: качество маршрутизации и аргументов
// на наборе docs/evaluation/lab2-routing.json.
//
// Для каждого запроса агент получает ровно то же, что в боте: инструкцию режима
// /study, правила агента, схемы инструментов от настоящего MCP-сервера (в памяти)
// и фиксированное «сейчас» из evaluation_context. Оценивается первое решение
// модели (ответ, уточнение или вызов инструмента с аргументами). Инструменты
// не выполняются, напоминания не создаются.
//
//	go run ./cmd/routing                      # весь набор, метка v1
//	go run ./cmd/routing -label v2-desc       # повторный прогон после изменения
//	go run ./cmd/routing -only reminder_3     # один случай
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/config"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/logging"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/mcpserver"
)

func main() {
	envFile := flag.String("env-file", ".env", "файл с настройками")
	setPath := flag.String("set", "docs/evaluation/lab2-routing.json", "набор запросов")
	outDir := flag.String("out", "docs/experiments", "каталог для результатов")
	label := flag.String("label", "v1", "метка прогона (например, v2-описание-инструмента)")
	only := flag.String("only", "", "выполнить только case с этим id")
	temperature := flag.Float64("temperature", 0.0, "temperature для всех запросов")
	pause := flag.Duration("pause", 3*time.Second, "пауза между запросами к модели")
	lab3 := flag.Bool("lab3", false, "оценить Router и специалистов ЛР3")
	resume := flag.String("resume", "", "JSON предыдущего прогона ЛР3 для продолжения")
	flag.Parse()

	entry := run
	if *lab3 {
		entry = func(envFile, setPath, outDir, label, only string, temperature float64, pause time.Duration) error {
			return runSupervisor(envFile, setPath, outDir, label, only, *resume, temperature, pause)
		}
	}
	if err := entry(*envFile, *setPath, *outDir, *label, *only, *temperature, *pause); err != nil {
		fmt.Fprintln(os.Stderr, "Ошибка:", err)
		os.Exit(1)
	}
}

func run(envFile, setPath, outDir, label, only string, temperature float64, pause time.Duration) error {
	ds, err := LoadDataset(setPath)
	if err != nil {
		return err
	}
	if only != "" {
		ds.Cases = filter(ds.Cases, only)
		if len(ds.Cases) == 0 {
			return fmt.Errorf("в наборе нет case %q", only)
		}
	}
	now, err := time.Parse(time.RFC3339, ds.Context.Now)
	if err != nil {
		return fmt.Errorf("evaluation_context.now: %w", err)
	}

	cfg, client, err := routingModel(envFile)
	if err != nil {
		return err
	}
	tools, err := dryRunTools(now)
	if err != nil {
		return err
	}

	var results []Result
	for i, c := range ds.Cases {
		if i > 0 {
			time.Sleep(pause)
		}
		fmt.Fprintf(os.Stderr, "[%d/%d] %s…\n", i+1, len(ds.Cases), c.ID)
		results = append(results, runCase(client, tools, ds.Context.Timezone, now, temperature, c))
	}

	rep := Report(results, ReportMeta{Model: cfg.LLMModel, BaseURL: cfg.LLMBaseURL, Label: label,
		Set: setPath, Now: ds.Context.Now, Timezone: ds.Context.Timezone, Temperature: temperature,
		Started: time.Now()})
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	stamp := time.Now().Format("20060102-150405")
	base := filepath.Join(outDir, "lab2-routing-"+label+"-"+stamp)
	raw, _ := json.MarshalIndent(results, "", "  ")
	if err := os.WriteFile(base+".json", raw, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(base+".md", []byte(rep), 0o644); err != nil {
		return err
	}
	fmt.Println("Результаты:", base+".md")
	return nil
}

func routingModel(envFile string) (config.Config, *llm.Client, error) {
	cfg, err := config.Load(envFile)
	if err != nil {
		return cfg, nil, err
	}
	log := logging.New(os.Stderr, cfg.LogLevel, cfg.Secrets())
	client, err := llm.New(llm.Options{BaseURL: cfg.LLMBaseURL, APIKey: cfg.LLMAPIKey, Model: cfg.LLMModel,
		ProxyURL: cfg.LLMProxyURL, Timeout: cfg.LLMTimeout, MaxOutputTokens: cfg.LLMMaxOutputTokens,
		MaxRetries: max(cfg.LLMMaxRetries, 3), Logger: log})
	return cfg, client, err
}

// recorder запоминает первое решение модели, а дальше отвечает заглушкой,
// чтобы агент не делал лишних запросов.
type recorder struct {
	inner llm.Completer
	first *llm.Response
	err   error
}

func (r *recorder) Model() string { return r.inner.Model() }

func (r *recorder) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if r.first != nil || r.err != nil {
		return llm.Response{Text: "—"}, nil
	}
	resp, err := r.inner.Complete(ctx, req)
	if err != nil {
		r.err = err
		return llm.Response{}, err
	}
	r.first = &resp
	return resp, nil
}

// dryTools — настоящие схемы от MCP-сервера, но без выполнения инструментов.
type dryTools struct{ assistant.Toolbox }

func (dryTools) Call(context.Context, string, json.RawMessage, map[string]any) (json.RawMessage, error) {
	return nil, &mcpclient.Error{Code: "dry_run", Msg: "эксперимент: инструменты не выполняются"}
}

func dryRunTools(now time.Time) (assistant.Toolbox, error) {
	sched, err := mcpserver.LoadSchedule("data/schedule.json")
	if err != nil {
		return nil, err
	}
	dial := func() (mcp.Transport, error) {
		srv, err := mcpserver.New(mcpserver.Deps{Weather: &mcpserver.WeatherClient{}, Schedule: sched,
			Now: func() time.Time { return now }})
		if err != nil {
			return nil, err
		}
		st, ct := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(context.Background(), st, nil); err != nil {
			return nil, err
		}
		return ct, nil
	}
	c := mcpclient.New(dial, nil)
	if err := c.Connect(context.Background()); err != nil {
		return nil, err
	}
	return dryTools{c}, nil
}

// runCase — один запрос с пустой историей в отдельном сервисе.
func runCase(client llm.Completer, tools assistant.Toolbox, tz string, now time.Time, temp float64, c Case) Result {
	rec := &recorder{inner: client}
	store := assistanttest.NewMemStore()
	mem := assistanttest.NewAgentMem(func() time.Time { return now })
	svc := assistant.NewService(store, rec, assistant.Limits{MaxMessages: 20, MaxChars: 16000}, nil)
	_ = svc.EnableAgent(assistant.AgentOptions{Store: mem, Tools: tools, TrustSecret: "dry-run",
		DefaultZone: tz, Now: func() time.Time { return now }})
	ctx := context.Background()
	_ = store.SetTemperature(ctx, 1, temp)
	_, _ = svc.SetTimezone(ctx, 1, tz)
	_, _ = svc.AskUpdate(ctx, 1, 1, c.Query, "eval-"+c.ID)

	res := Result{Case: c}
	switch {
	case rec.err != nil:
		res.Actual, res.Error = "error", rec.err.Error()
	case rec.first == nil:
		res.Actual, res.Error = "error", "модель не вызвана"
	default:
		res.Actual, res.Arguments = decision(*rec.first)
	}
	Score(&res)
	return res
}

// decision — первое действие модели из структурированного поля tool_calls.
func decision(r llm.Response) (string, map[string]any) {
	if len(r.ToolCalls) == 0 {
		return "respond", map[string]any{}
	}
	call := r.ToolCalls[0]
	args := map[string]any{}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		args = map[string]any{"_raw": call.Arguments}
	}
	if call.Name == "ask_clarification" {
		return "clarify", args
	}
	return call.Name, args
}

func filter(cs []Case, id string) []Case {
	var out []Case
	for _, c := range cs {
		if c.ID == id {
			out = append(out, c)
		}
	}
	return out
}
