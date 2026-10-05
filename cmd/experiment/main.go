// Команда experiment выполняет эксперимент ЛР1 по набору запросов из JSON-файла.
//
// Для каждого случая (case) из набора и каждого значения temperature делается
// runs независимых запросов с пустой историей (эквивалент /reset перед каждым
// запуском). Результат — Markdown-файл с таблицей для отчёта и полными ответами.
//
//	go run ./cmd/experiment                          # весь набор
//	go run ./cmd/experiment -only temperature        # один случай
//	go run ./cmd/experiment -set мой-набор.json
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"itmo-tg-ai/internal/config"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/logging"
	"itmo-tg-ai/internal/modes"
)

// main разбирает флаги командной строки и запускает эксперимент.
func main() {
	envFile := flag.String("env-file", ".env", "файл с настройками")
	setPath := flag.String("set", "docs/evaluation/lab1-temperature.json", "JSON-файл с набором запросов")
	only := flag.String("only", "", "выполнить только case с этим id")
	outDir := flag.String("out", "docs/experiments", "каталог для результатов")
	// Бесплатные модели отвечают 429 на частые запросы — делаем паузу между ними.
	pause := flag.Duration("pause", 3*time.Second, "пауза между запросами к модели")
	flag.Parse()

	if err := run(*envFile, *setPath, *only, *outDir, *pause); err != nil {
		fmt.Fprintln(os.Stderr, "Ошибка:", err)
		os.Exit(1)
	}
}

// run загружает набор, выполняет все запросы и записывает результат в Markdown-файл.
func run(envFile, setPath, only, outDir string, pause time.Duration) error {
	// 1. Набор запросов. Проверяется целиком до первого обращения к модели.
	ds, err := LoadDataset(setPath)
	if err != nil {
		return err
	}
	if only != "" {
		var picked []Case
		for _, c := range ds.Cases {
			if c.ID == only {
				picked = append(picked, c)
			}
		}
		if len(picked) == 0 {
			return fmt.Errorf("в наборе нет case с id %q", only)
		}
		ds.Cases = picked
	}

	// 2. Те же настройки, что у бота: адрес API, ключ, модель, лимит токенов.
	cfg, err := config.Load(envFile)
	if err != nil {
		return err
	}
	log := logging.New(os.Stderr, cfg.LogLevel, cfg.Secrets())
	// В эксперименте повторов больше, чем у бота: отказ из-за перегрузки (429) —
	// это не ответ модели, и повтор того же запроса не искажает выборку.
	client, err := llm.New(llm.Options{
		BaseURL: cfg.LLMBaseURL, APIKey: cfg.LLMAPIKey, Model: cfg.LLMModel, ProxyURL: cfg.LLMProxyURL,
		Timeout: cfg.LLMTimeout, MaxOutputTokens: cfg.LLMMaxOutputTokens, MaxRetries: max(cfg.LLMMaxRetries, 3),
		Logger: log,
	})
	if err != nil {
		return err
	}

	// 3. Шапка отчёта: условия эксперимента, которые нужно указать в отчёте.
	started := time.Now()
	fmt.Fprintf(os.Stderr, "Набор %s: %d случаев, %d запросов к модели.\n", setPath, len(ds.Cases), ds.TotalRequests())
	var report, answers strings.Builder
	fmt.Fprintf(&report, "# Эксперимент ЛР1\n\n")
	fmt.Fprintf(&report, "- Дата: %s\n- Модель: %s\n- Базовый URL API: %s\n- Набор запросов: %s\n",
		started.Format("2006-01-02 15:04 MST"), cfg.LLMModel, cfg.LLMBaseURL, setPath)
	fmt.Fprintf(&report, "- Постоянные настройки: max_tokens=%d, история пуста перед каждым запросом, остальные параметры по умолчанию\n",
		cfg.LLMMaxOutputTokens)
	fmt.Fprintf(&report, "- Пауза между запросами: %s; при временной ошибке (429, 5xx, тайм-аут) до %d повторов того же запроса\n\n",
		pause, max(cfg.LLMMaxRetries, 3))

	// 4. Случаи по очереди.
	first := true
	for _, c := range ds.Cases {
		if err := runCase(client, c, pause, &first, &report, &answers); err != nil {
			return err
		}
	}

	// 5. Файл с меткой времени, чтобы повторные эксперименты не затирали друг друга.
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(outDir, "lab1-"+started.Format("20060102-150405")+".md")
	content := report.String() + "Столбцы «Формат соблюдён» и «Наблюдения» заполняются вручную по критериям каждого случая.\n\n# Ответы\n\n" + answers.String()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}
	fmt.Println("Результаты сохранены:", path)
	return nil
}

// runCase выполняет один случай: len(Temperatures) × Runs запросов.
// first — признак самого первого запроса всего эксперимента (перед ним пауза не нужна).
func runCase(client *llm.Client, c Case, pause time.Duration, first *bool, report, answers *strings.Builder) error {
	// Инструкция и few-shot-примеры режима — ровно то, что получает бот.
	mode, _ := modes.Get(c.Mode) // режим уже проверен в LoadDataset
	fixed := mode.Messages()
	instruction := "инструкция режима /" + mode.ID
	// system_file: подменяем инструкцию, чтобы сравнить исходный и улучшенный промпт.
	if c.SystemFile != "" {
		b, err := os.ReadFile(c.SystemFile)
		if err != nil {
			return fmt.Errorf("case %q: %w", c.ID, err)
		}
		fixed = []domain.Message{{Role: domain.RoleSystem, Content: strings.TrimSpace(string(b))}}
		instruction = "из файла " + c.SystemFile
	}
	// История пустая — как после /reset. Запрос одинаковый для всех запусков случая.
	messages := append(fixed, domain.Message{Role: domain.RoleUser, Content: c.Prompt})

	fmt.Fprintf(report, "## %s\n\n", c.ID)
	if c.Purpose != "" {
		fmt.Fprintf(report, "%s.\n\n", c.Purpose)
	}
	fmt.Fprintf(report, "- Режим: /%s\n- Системная инструкция: %s\n- Запрос: %q\n", mode.ID, instruction, c.Prompt)
	if len(c.Criteria) > 0 {
		report.WriteString("- Признаки хорошего ответа:\n")
		for _, cr := range c.Criteria {
			fmt.Fprintf(report, "  - %s\n", cr)
		}
	}
	report.WriteString("\n| № | temperature | Длина, симв. | Токены (prompt/completion) | Формат соблюдён | Наблюдения |\n")
	report.WriteString("|---:|---:|---:|---|---|---|\n")

	n := 0
	for _, t := range c.Temperatures {
		for i := 0; i < c.Runs; i++ {
			n++
			if !*first {
				time.Sleep(pause)
			}
			*first = false
			fmt.Fprintf(os.Stderr, "[%s] запуск %d: temperature=%s…\n", c.ID, n, domain.FormatTemperature(t))
			resp, err := client.Complete(context.Background(), llm.Request{
				Messages: messages, Temperature: t, RequestID: fmt.Sprintf("%s-%02d", c.ID, n),
			})
			// Ошибку тоже записываем в таблицу: удачные ответы не отбираем.
			text, tokens := "", "—"
			if err != nil {
				text = "ОШИБКА: " + err.Error()
			} else {
				text = resp.Text
				tokens = fmt.Sprintf("%d/%d", resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
				if resp.Truncated {
					tokens += " (обрезан)"
				}
			}
			fmt.Fprintf(report, "| %d | %s | %d | %s | да/нет | |\n",
				n, domain.FormatTemperature(t), utf8.RuneCountInString(text), tokens)
			fmt.Fprintf(answers, "## %s — запуск %d, temperature=%s\n\n```text\n%s\n```\n\n",
				c.ID, n, domain.FormatTemperature(t), text)
		}
	}
	report.WriteString("\n")
	return nil
}
