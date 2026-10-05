// Package storage хранит настройки пользователей и историю диалогов в PostgreSQL.
//
// db.go — подключение к базе и миграции; postgres.go — запросы к таблицам.
package storage

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationFiles — SQL-файлы из папки migrations, встроенные в бинарник при сборке
// (директива go:embed). Поэтому в Docker-образ не нужно отдельно копировать .sql.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// Произвольный ключ advisory lock: два процесса не применят миграции одновременно.
const migrationLockID = 7_240_311_001

// Connect создаёт один пул на всё приложение и проверяет его запросом SELECT 1.
// Пул сам открывает и переиспользует соединения — не нужно подключаться на каждое сообщение.
func Connect(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		// Текст ошибки разбора может содержать строку подключения с паролем.
		return nil, fmt.Errorf("некорректные параметры подключения к PostgreSQL")
	}
	cfg.MinConns = 1                                // держим одно соединение открытым
	cfg.MaxConns = 5                                // учебному боту больше не нужно
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second // не ждём вечно недоступную БД
	return ConnectConfig(ctx, cfg)
}

// ConnectConfig — то же, что Connect, но с готовой конфигурацией пула.
// Нужна интеграционным тестам: они подставляют свою схему (search_path).
func ConnectConfig(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("подключение к PostgreSQL: %w", err)
	}
	// pgxpool подключается лениво — проверяем сразу, что база реально отвечает.
	if err := Ping(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// Ping выполняет SELECT 1 не дольше 3 секунд. Используется при запуске и в /health.
func Ping(ctx context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("PostgreSQL не ответил на SELECT 1: %w", err)
	}
	return nil
}

// Migrate применяет новые файлы из migrations/ по порядку имён. Применённые версии
// записываются в schema_migrations, поэтому повторный запуск ничего не меняет.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	// Список файлов миграций, отсортированный по имени: 001_..., 002_...
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)

	// Берём одно соединение из пула: advisory lock привязан к соединению,
	// поэтому блокировка и все миграции должны идти через одно и то же.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("миграции: %w", err)
	}
	defer conn.Release()

	// Блокировка на уровне PostgreSQL: если запущено два экземпляра бота,
	// второй подождёт, пока первый закончит миграции.
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("миграции: блокировка: %w", err)
	}
	// Снимаем блокировку при выходе. WithoutCancel — чтобы снять даже если ctx уже отменён.
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockID) //nolint:errcheck

	// Служебная таблица со списком уже применённых миграций.
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("миграции: %w", err)
	}

	for _, name := range names {
		// "migrations/001_lab1.sql" → версия "001_lab1".
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		body, err := migrationFiles.ReadFile(name)
		if err != nil {
			return err
		}
		// Каждая миграция — в своей транзакции: либо применилась целиком, либо никак.
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			// Пытаемся записать версию. Если она уже есть (ON CONFLICT DO NOTHING),
			// RowsAffected == 0 — миграция применялась раньше, пропускаем.
			tag, err := tx.Exec(ctx,
				"INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING", version)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			// Новая миграция — выполняем её SQL.
			_, err = tx.Exec(ctx, string(body))
			return err
		})
		if err != nil {
			return fmt.Errorf("миграция %s: %w", version, err)
		}
	}
	return nil
}
