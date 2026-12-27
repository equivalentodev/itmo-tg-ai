// Команда mcp-server — MCP-сервер ЛР2 с транспортом stdio.
//
// Обычно его запускает бот как дочерний процесс (MCP_SERVER_COMMAND). Для
// независимой проверки можно подключить MCP Inspector:
//
//	npx @modelcontextprotocol/inspector bin/mcp-server
//
// stdout занят протоколом MCP, поэтому журнал пишется только в stderr.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/config"
	"itmo-tg-ai/internal/logging"
	"itmo-tg-ai/internal/mcpserver"
	"itmo-tg-ai/internal/storage"
)

func main() {
	envFile := flag.String("env-file", ".env", "файл с настройками (переменные окружения важнее)")
	flag.Parse()

	cfg, err := config.LoadMCPServer(*envFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log := logging.New(os.Stderr, cfg.LogLevel, cfg.Secrets()).With("component", "mcp-server")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, log); err != nil {
		log.Error("MCP-сервер остановлен с ошибкой", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.MCPServer, log *slog.Logger) error {
	schedule, err := mcpserver.LoadSchedule(cfg.ScheduleFile)
	if err != nil {
		return err
	}

	// База нужна только add_reminder. Если она недоступна, погода и расписание
	// продолжают работать, а add_reminder честно возвращает ошибку.
	var reminders mcpserver.ReminderRepo
	if cfg.PostgresPassword != "" {
		pool, err := storage.Connect(ctx, cfg.DatabaseURL())
		if err != nil {
			log.Warn("PostgreSQL недоступен, add_reminder отключён", "error", err)
		} else {
			defer pool.Close()
			if err := storage.Migrate(ctx, pool); err != nil {
				return err
			}
			reminders = storage.NewReminderStore(pool)
		}
	}
	if cfg.DevOwnerID != 0 {
		log.Warn("MCP_DEV_OWNER_ID задан: вызовы без доверенного контекста пишутся тестовому владельцу. Только для тестовой БД!")
	}

	srv, err := mcpserver.New(mcpserver.Deps{
		Materials: true,
		Weather: mcpserver.NewWeatherClient(cfg.WeatherGeocodingURL, cfg.WeatherForecastURL,
			cfg.WeatherTimeout, 1),
		Schedule:    schedule,
		Reminders:   reminders,
		TrustSecret: cfg.TrustSecret,
		DevOwnerID:  cfg.DevOwnerID,
		Log:         log,
	})
	if err != nil {
		return err
	}
	log.Info("MCP-сервер запущен (stdio)", "schedule_timezone", schedule.Location.String(),
		"reminders", reminders != nil)
	// Run обслуживает одну сессию, пока клиент не закроет stdin или не придёт сигнал.
	return srv.Run(ctx, &mcp.StdioTransport{})
}
