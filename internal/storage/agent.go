package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"itmo-tg-ai/internal/domain"
)

// Методы ЛР2 для бота: часовой пояс, подготовленные действия и аудит.
// Напоминания (таблица reminders) пишет MCP-сервер — см. reminders.go.

// GetTimezone возвращает IANA-зону пользователя или "" — зона не задана.
func (s *Store) GetTimezone(ctx context.Context, chatID int64) (string, error) {
	var tz *string
	err := s.pool.QueryRow(ctx, `SELECT timezone FROM user_settings WHERE chat_id = $1`, chatID).Scan(&tz)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && tz == nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("чтение часового пояса: %w", err)
	}
	return *tz, nil
}

// SetTimezone сохраняет зону (имя уже проверено timeutil.LoadZone).
func (s *Store) SetTimezone(ctx context.Context, chatID int64, tz string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO user_settings (chat_id, mode, temperature, timezone)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (chat_id) DO UPDATE SET timezone = EXCLUDED.timezone, updated_at = now()`,
		chatID, domain.DefaultMode, domain.DefaultTemperature, tz)
	if err != nil {
		return fmt.Errorf("сохранение часового пояса: %w", err)
	}
	return nil
}

const pendingColumns = `id::text, chat_id, source_update_id, text, remind_at, timezone, status,
	COALESCE(reminder_id, 0), expires_at, schedule_authorized`

func scanPending(row pgx.Row) (domain.PendingAction, error) {
	var a domain.PendingAction
	var status string
	err := row.Scan(&a.ID, &a.ChatID, &a.SourceUpdateID, &a.Text, &a.RemindAt, &a.Timezone, &status,
		&a.ReminderID, &a.ExpiresAt, &a.ScheduleAuthorized)
	a.Status = domain.ActionStatus(status)
	return a, err
}

// CreatePending сохраняет подготовленное напоминание со сроком ttl.
// Если действие из этого же Telegram update уже есть (повторная доставка),
// возвращает существующее и created=false — вторая операция не создаётся.
// Новое действие делает прежние неподтверждённые действия пользователя
// недействительными (superseded): подтверждение не переносится на другое действие.
func (s *Store) CreatePending(ctx context.Context, a domain.PendingAction, ttl time.Duration) (domain.PendingAction, bool, error) {
	var out domain.PendingAction
	created := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `INSERT INTO pending_actions
			(id, chat_id, source_update_id, kind, text, remind_at, timezone, status, expires_at, schedule_authorized)
			VALUES ($1, $2, $3, 'add_reminder', $4, $5, $6, 'pending', now() + make_interval(secs => $7), $8)
			ON CONFLICT (chat_id, source_update_id) DO NOTHING
			RETURNING `+pendingColumns,
			a.ID, a.ChatID, a.SourceUpdateID, a.Text, a.RemindAt, a.Timezone, ttl.Seconds(), a.ScheduleAuthorized)
		var err error
		out, err = scanPending(row)
		if errors.Is(err, pgx.ErrNoRows) {
			// Повтор того же update: отдаём уже подготовленное действие.
			out, err = scanPending(tx.QueryRow(ctx, `SELECT `+pendingColumns+` FROM pending_actions
				WHERE chat_id = $1 AND source_update_id = $2`, a.ChatID, a.SourceUpdateID))
			return err
		}
		if err != nil {
			return err
		}
		created = true
		_, err = tx.Exec(ctx, `UPDATE pending_actions SET status = 'superseded', updated_at = now()
			WHERE chat_id = $1 AND status = 'pending' AND id <> $2`, a.ChatID, out.ID)
		return err
	})
	if err != nil {
		return domain.PendingAction{}, false, fmt.Errorf("подготовка действия: %w", err)
	}
	return out, created, nil
}

// ClaimPending атомарно переводит действие pending → executing.
// Условие в одном UPDATE (владелец, статус, срок) гарантирует, что из двух
// одновременных нажатий выиграет только одно, а чужой chat_id строку не найдёт.
// Если перевести нельзя, возвращает *domain.ActionStateError с текущим состоянием.
func (s *Store) ClaimPending(ctx context.Context, chatID int64, id string) (domain.PendingAction, error) {
	a, err := scanPending(s.pool.QueryRow(ctx, `UPDATE pending_actions
		SET status = 'executing', updated_at = now()
		WHERE id = $1 AND chat_id = $2 AND status = 'pending' AND expires_at > now()
		RETURNING `+pendingColumns, id, chatID))
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.PendingAction{}, fmt.Errorf("подтверждение действия: %w", err)
	}
	return domain.PendingAction{}, s.stateError(ctx, chatID, id)
}

// CancelPending переводит pending → cancelled (только владельцем и до истечения срока).
func (s *Store) CancelPending(ctx context.Context, chatID int64, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE pending_actions SET status = 'cancelled', updated_at = now()
		WHERE id = $1 AND chat_id = $2 AND status = 'pending' AND expires_at > now()`, id, chatID)
	if err != nil {
		return fmt.Errorf("отмена действия: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.stateError(ctx, chatID, id)
}

// stateError объясняет, почему действие не удалось подтвердить или отменить.
// Просроченное pending помечается expired.
func (s *Store) stateError(ctx context.Context, chatID int64, id string) error {
	var status string
	var reminderID int64
	var expired bool
	err := s.pool.QueryRow(ctx, `SELECT status, COALESCE(reminder_id, 0), expires_at <= now()
		FROM pending_actions WHERE id = $1 AND chat_id = $2`, id, chatID).Scan(&status, &reminderID, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return &domain.ActionStateError{} // нет или чужое — не различаем, чтобы не раскрывать
	}
	if err != nil {
		return fmt.Errorf("чтение действия: %w", err)
	}
	if status == string(domain.ActionPending) && expired {
		if _, err := s.pool.Exec(ctx, `UPDATE pending_actions SET status = 'expired', updated_at = now()
			WHERE id = $1 AND status = 'pending'`, id); err != nil {
			return fmt.Errorf("истечение действия: %w", err)
		}
		status = string(domain.ActionExpired)
	}
	return &domain.ActionStateError{Status: domain.ActionStatus(status), ReminderID: reminderID}
}

// CompletePending: executing → done и номер созданного напоминания.
func (s *Store) CompletePending(ctx context.Context, id string, reminderID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE pending_actions SET status = 'done', reminder_id = $2, updated_at = now()
		WHERE id = $1 AND status = 'executing'`, id, reminderID)
	if err != nil {
		return fmt.Errorf("завершение действия: %w", err)
	}
	return nil
}

// ReleasePending: executing → pending после сбоя вызова, чтобы можно было нажать ещё раз.
// Повтор безопасен: add_reminder идемпотентен по id действия.
func (s *Store) ReleasePending(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE pending_actions SET status = 'pending', updated_at = now()
		WHERE id = $1 AND status = 'executing'`, id)
	if err != nil {
		return fmt.Errorf("возврат действия: %w", err)
	}
	return nil
}

// AddAudit сохраняет событие аудита.
func (s *Store) AddAudit(ctx context.Context, e domain.AuditEvent) error {
	var tool *string
	if e.Tool != "" {
		tool = &e.Tool
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO agent_audit
		(chat_id, request_id, action, tool_name, args_summary, validation, execution, reason, duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		e.ChatID, e.RequestID, string(e.Action), tool, e.ArgsSummary, e.Validation, e.Execution, e.Reason,
		e.Duration.Milliseconds())
	if err != nil {
		return fmt.Errorf("запись аудита: %w", err)
	}
	return nil
}

// LastAudit — последнее событие пользователя; ok=false, если событий нет.
func (s *Store) LastAudit(ctx context.Context, chatID int64) (domain.AuditEvent, bool, error) {
	var e domain.AuditEvent
	var action string
	var tool *string
	var ms int64
	err := s.pool.QueryRow(ctx, `SELECT chat_id, request_id, created_at, action, tool_name, args_summary,
		validation, execution, reason, duration_ms
		FROM agent_audit WHERE chat_id = $1 ORDER BY id DESC LIMIT 1`, chatID).
		Scan(&e.ChatID, &e.RequestID, &e.At, &action, &tool, &e.ArgsSummary, &e.Validation, &e.Execution, &e.Reason, &ms)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.AuditEvent{}, false, nil
	}
	if err != nil {
		return domain.AuditEvent{}, false, fmt.Errorf("чтение аудита: %w", err)
	}
	e.Action = domain.AgentAction(action)
	if tool != nil {
		e.Tool = *tool
	}
	e.Duration = time.Duration(ms) * time.Millisecond
	return e, true, nil
}
