// Команда bot запускает Telegram-бота: `go run ./cmd/bot` или `bot healthcheck`.
//
// Этот файл — «сборочный цех»: здесь нет бизнес-логики, только создание всех
// компонентов в правильном порядке, связывание их друг с другом и запуск.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/config"
	"itmo-tg-ai/internal/health"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/logging"
	"itmo-tg-ai/internal/mcpclient"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/storage"
	"itmo-tg-ai/internal/telegram"
	"itmo-tg-ai/internal/trust"
)

// main — точка входа программы. Разбирает аргументы, загружает настройки,
// создаёт логгер и запускает run. Сама почти ничего не делает, чтобы все
// ресурсы (БД, соединения) открывались и закрывались внутри run через defer.
func main() {
	// Флаг -env-file: какой файл с настройками читать. По умолчанию .env.
	// flag.String возвращает указатель — значение появится после flag.Parse().
	envFile := flag.String("env-file", ".env", "файл с настройками")
	// Разбираем аргументы командной строки (os.Args) и заполняем флаги.
	flag.Parse()

	// Читаем и проверяем все настройки. При ошибке печатаем понятное сообщение
	// (без значений секретов) и выходим с кодом 1. Логгера ещё нет: ему самому
	// нужны настройки (уровень логов и список секретов для маскировки).
	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Подкоманда `bot healthcheck`: не запускает бота, а проверяет уже работающий
	// экземпляр через его /health. Её вызывает Docker HEALTHCHECK.
	if flag.Arg(0) == "healthcheck" {
		if err := health.Check(cfg.HealthPort); err != nil {
			fmt.Println("Приложение не готово: проверьте запуск бота, подключение БД и логи.")
			os.Exit(1)
		}
		fmt.Println("Приложение готово: polling работает, PostgreSQL отвечает на SELECT 1.")
		return
	}

	// Логгер, который пишет в stderr и заменяет секреты на [скрыто].
	log := logging.New(os.Stderr, cfg.LogLevel, cfg.Secrets())

	// Контекст, который отменится при Ctrl+C (SIGINT), `docker stop` (SIGTERM)
	// или закрытии терминала (SIGHUP). Отмена ctx — сигнал всем частям программы
	// штатно остановиться. stop снимает перехват сигналов; defer гарантирует это при любом выходе.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	// Отдельная горутина ждёт первого сигнала. main в это время заблокирован в run,
	// поэтому сам отреагировать не может.
	go func() {
		// После первого сигнала снимаем перехват: если штатная остановка зависнет,
		// повторный Ctrl+C завершит процесс сразу.
		<-ctx.Done()
		log.Info("получен сигнал остановки, завершаю работу (повторный Ctrl+C — немедленный выход)")
		stop()
	}()

	// run работает, пока бот не остановят. Если вернул ошибку — его defer уже
	// отработали (БД закрыта), можно выходить с кодом 1.
	if err := run(ctx, cfg, log); err != nil {
		log.Error("бот остановлен с ошибкой", "error", err)
		os.Exit(1)
	}
	log.Info("бот остановлен")
}

// run создаёт все компоненты, запускает polling и блокируется до отмены ctx.
// Порядок важен: сначала то, без чего бот бесполезен (БД, Telegram), — чтобы
// ошибка настройки обнаружилась сразу при запуске, а не на первом сообщении.
func run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	// 1. База данных: один пул соединений на всё приложение.
	pool, err := storage.Connect(ctx, cfg.DatabaseURL())
	if err != nil {
		return err
	}
	// Закроется, когда run вернётся (в том числе после Ctrl+C).
	defer pool.Close()

	// 2. Миграции: создаём или обновляем таблицы. Повторный запуск безопасен.
	if err := storage.Migrate(ctx, pool); err != nil {
		return err
	}
	log.Info("PostgreSQL подключён, миграции применены")

	// 3. Клиент языковой модели: знает адрес API, ключ, модель, тайм-ауты и повторы.
	completer, err := llm.New(llm.Options{
		BaseURL:         cfg.LLMBaseURL,
		APIKey:          cfg.LLMAPIKey,
		Model:           cfg.LLMModel,
		ProxyURL:        cfg.LLMProxyURL,
		Timeout:         cfg.LLMTimeout,
		MaxOutputTokens: cfg.LLMMaxOutputTokens,
		MaxRetries:      cfg.LLMMaxRetries,
		Logger:          log,
	})
	if err != nil {
		return err
	}

	// 4. Сервис ассистента — бизнес-логика. Получает хранилище и модель через
	// интерфейсы, поэтому в тестах их можно подменить заглушками.
	store := storage.NewStore(pool)
	svc := assistant.NewService(store, completer, assistant.Limits{
		MaxMessages: cfg.HistoryMaxMessages,
		MaxChars:    cfg.HistoryMaxChars,
	}, log)

	// 5. MCP (ЛР2): бот запускает собственный MCP-сервер дочерним процессом (stdio).
	// Секрет подписи владельца знают только бот и этот процесс. Серверу передаются
	// только нужные ему переменные — без токена Telegram и ключа LLM.
	secret := cfg.MCPTrustSecret
	if secret == "" {
		secret = trust.NewSecret()
	}
	serverEnv := map[string]string{"MCP_TRUST_SECRET": secret}
	for k, v := range cfg.MCPServerEnv {
		serverEnv[k] = v
	}
	tools := mcpclient.New(mcpclient.CommandDialer(cfg.MCPServerCommand, serverEnv, os.Stderr), log)
	defer tools.Close()
	if err := tools.Connect(ctx); err != nil {
		// Не фатально: бот отвечает без инструментов и сообщает об этом, когда они нужны.
		log.Warn("MCP-сервер недоступен, бот работает без инструментов", "command", cfg.MCPServerCommand, "error", err)
	}
	if err := svc.EnableAgent(assistant.AgentOptions{Store: store, Tools: tools, TrustSecret: secret,
		DefaultZone: cfg.AgentDefaultTimezone, CitySettings: store}); err != nil {
		return err
	}
	weatherConfig, err := config.ParseMCPServer(serverEnv)
	if err != nil {
		return err
	}
	svc.EnableSupervisor(store)
	svc.EnableNotifications(store, mcpserver.NewWeatherClient(weatherConfig.WeatherGeocodingURL,
		weatherConfig.WeatherForecastURL, weatherConfig.WeatherTimeout, 1))

	// Общий срок ответа: до MaxLLMRounds обращений к модели (с повторами),
	// MCP-вызовы и запас на БД.
	askTimeout := time.Duration((assistant.MaxLLMRounds+1)*(cfg.LLMMaxRetries+1))*(cfg.LLMTimeout+time.Second) + 30*time.Second

	// 6. Telegram: обработчик сообщений и сам клиент Bot API.
	// Они ссылаются друг на друга: бот вызывает обработчик для каждого update,
	// а обработчик через бота отправляет ответы. Поэтому сначала создаём
	// обработчик без отправителя (nil), потом бота, потом связываем их.
	handler := telegram.NewHandler(svc, nil, log, askTimeout)
	b, err := telegram.NewBot(cfg.BotToken, cfg.TelegramProxyURL, log, handler)
	if err != nil {
		return err
	}
	sender := telegram.BotSender{B: b}
	handler.SetSender(sender)

	// 7. Проверки Telegram при запуске — не дольше 30 секунд.
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// getMe проверяет токен и сетевой доступ к Telegram (в т.ч. через прокси).
	_, err = b.GetMe(initCtx)
	if err != nil {
		return fmt.Errorf("Telegram недоступен или токен неверен: %w", err)
	}
	// Polling и webhook одновременно не работают — если webhook включён, выходим.
	webhook, err := b.GetWebhookInfo(initCtx)
	if err != nil {
		return fmt.Errorf("Telegram: getWebhookInfo: %w", err)
	}
	if webhook.URL != "" {
		return errors.New("у бота установлен webhook: удалите его перед запуском polling или используйте отдельного бота")
	}
	// Меню команд в клиенте Telegram (кнопка «Menu»). Не критично — только предупреждаем.
	if err := telegram.RegisterCommands(initCtx, b); err != nil {
		log.Warn("не удалось обновить меню команд", "error", err)
	}

	// 8. Служебный /health на 127.0.0.1: проверяет БД и то, что polling работает.
	state := &health.State{Ping: func(ctx context.Context) error { return storage.Ping(ctx, pool) }}
	if err := health.Serve(ctx, state, cfg.HealthPort); err != nil {
		return err
	}

	// 9. Запуск. b.Start внутри крутит бесконечный цикл getUpdates (long polling)
	// и воркеров, которые вызывают handler.Handle для каждого сообщения.
	// Здесь run «застревает» до отмены ctx, поэтому программа не завершается.
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		svc.RunNotifications(workerCtx, sender)
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()
	log.Info("Telegram доступен, запускаю polling", "model", cfg.LLMModel)
	state.Polling.Store(true)
	b.Start(ctx) // блокируется до сигнала остановки и ждёт завершения обработчиков
	state.Polling.Store(false)
	return nil
}
