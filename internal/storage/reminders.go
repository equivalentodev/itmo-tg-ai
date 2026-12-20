package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"itmo-tg-ai/internal/domain"
)

// ReminderStore — таблица reminders. Используется только MCP-сервером
// (инструмент add_reminder), бот напоминания напрямую не пишет.
type ReminderStore struct{ pool *pgxpool.Pool }

// NewReminderStore создаёт репозиторий напоминаний.
func NewReminderStore(pool *pgxpool.Pool) *ReminderStore { return &ReminderStore{pool: pool} }

// ErrActionKeyOwner — ключ действия уже использован другим владельцем.
var ErrActionKeyOwner = errors.New("ключ действия принадлежит другому пользователю")

// AddReminder создаёт напоминание идемпотентно: повтор с тем же actionKey
// возвращает существующую запись и Created=false.
// ON CONFLICT DO NOTHING безопасен при конкурентных вызовах: уникальный индекс
// гарантирует, что из двух одновременных INSERT строку создаст только один.
func (s *ReminderStore) AddReminder(ctx context.Context, chatID int64, actionKey, text string,
	remindAt time.Time, tz string) (domain.Reminder, error) {
	r := domain.Reminder{ChatID: chatID, Text: text, RemindAt: remindAt, Timezone: tz}
	err := s.pool.QueryRow(ctx, `INSERT INTO reminders (chat_id, action_key, text, remind_at, timezone)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (action_key) DO NOTHING
		RETURNING id`, chatID, actionKey, text, remindAt, tz).Scan(&r.ID)
	if err == nil {
		r.Created = true
		return r, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Reminder{}, fmt.Errorf("создание напоминания: %w", err)
	}
	// Запись с этим ключом уже есть — возвращаем её, если она того же владельца.
	var owner int64
	err = s.pool.QueryRow(ctx, `SELECT id, chat_id, text, remind_at, timezone FROM reminders
		WHERE action_key = $1`, actionKey).Scan(&r.ID, &owner, &r.Text, &r.RemindAt, &r.Timezone)
	if err != nil {
		return domain.Reminder{}, fmt.Errorf("чтение напоминания: %w", err)
	}
	if owner != chatID {
		return domain.Reminder{}, ErrActionKeyOwner
	}
	return r, nil
}

// CountReminders — число напоминаний пользователя (для тестов и проверки дубликатов).
func (s *ReminderStore) CountReminders(ctx context.Context, chatID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM reminders WHERE chat_id = $1`, chatID).Scan(&n)
	return n, err
}
