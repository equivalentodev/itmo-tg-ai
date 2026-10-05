package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"itmo-tg-ai/internal/domain"
)

// Store — репозиторий настроек и истории. Все значения передаются параметрами SQL.
// Параметры ($1, $2, ...) подставляет драйвер, поэтому SQL-инъекция через текст
// сообщения невозможна. Store реализует интерфейс assistant.Store.
type Store struct{ pool *pgxpool.Pool }

// NewStore создаёт репозиторий поверх общего пула соединений.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ensureUser создаёт строку настроек со значениями по умолчанию, если её ещё нет.
const ensureUser = `INSERT INTO user_settings (chat_id, mode, temperature)
VALUES ($1, $2, $3) ON CONFLICT (chat_id) DO NOTHING`

// GetSettings читает настройки пользователя. Если пользователь пишет впервые
// (строки нет), возвращает значения по умолчанию, ничего не записывая.
func (s *Store) GetSettings(ctx context.Context, chatID int64) (domain.Settings, error) {
	var st domain.Settings
	err := s.pool.QueryRow(ctx,
		`SELECT mode, temperature, history_epoch FROM user_settings WHERE chat_id = $1`, chatID,
	).Scan(&st.Mode, &st.Temperature, &st.HistoryEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Settings{Mode: domain.DefaultMode, Temperature: domain.DefaultTemperature}, nil
	}
	if err != nil {
		return domain.Settings{}, fmt.Errorf("чтение настроек: %w", err)
	}
	return st, nil
}

// SetMode сохраняет режим и очищает историю в одной транзакции.
// pgx.BeginFunc сам делает COMMIT, если функция вернула nil, и ROLLBACK при ошибке.
func (s *Store) SetMode(ctx context.Context, chatID int64, mode string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// UPSERT: новому пользователю — создать строку, существующему — обновить режим
		// и увеличить history_epoch (это «пометка», что история очищена).
		if _, err := tx.Exec(ctx, `INSERT INTO user_settings (chat_id, mode, temperature)
			VALUES ($1, $2, $3)
			ON CONFLICT (chat_id) DO UPDATE
			SET mode = EXCLUDED.mode, history_epoch = user_settings.history_epoch + 1, updated_at = now()`,
			chatID, mode, domain.DefaultTemperature); err != nil {
			return fmt.Errorf("смена режима: %w", err)
		}
		// Удаляем историю только этого пользователя.
		if _, err := tx.Exec(ctx, `DELETE FROM messages WHERE chat_id = $1`, chatID); err != nil {
			return fmt.Errorf("очистка истории: %w", err)
		}
		return nil
	})
}

// SetTemperature сохраняет temperature. Режим и история не меняются.
// Значение дополнительно проверяет CHECK в таблице (только 0.0, 0.3, 0.7, 1.0).
func (s *Store) SetTemperature(ctx context.Context, chatID int64, t float64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO user_settings (chat_id, mode, temperature)
		VALUES ($1, $2, $3)
		ON CONFLICT (chat_id) DO UPDATE SET temperature = EXCLUDED.temperature, updated_at = now()`,
		chatID, domain.DefaultMode, t)
	if err != nil {
		return fmt.Errorf("сохранение temperature: %w", err)
	}
	return nil
}

// ResetHistory удаляет историю пользователя, режим и temperature не меняются.
func (s *Store) ResetHistory(ctx context.Context, chatID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Увеличиваем epoch, чтобы «запоздавший» ответ модели не попал в новую историю.
		if _, err := tx.Exec(ctx, `UPDATE user_settings
			SET history_epoch = history_epoch + 1, updated_at = now() WHERE chat_id = $1`, chatID); err != nil {
			return fmt.Errorf("сброс истории: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM messages WHERE chat_id = $1`, chatID); err != nil {
			return fmt.Errorf("сброс истории: %w", err)
		}
		return nil
	})
}

// RecentMessages возвращает до limit последних сообщений в хронологическом порядке.
func (s *Store) RecentMessages(ctx context.Context, chatID int64, limit int) ([]domain.Message, error) {
	// Берём limit самых новых (ORDER BY id DESC) — так LIMIT отсекает старые.
	rows, err := s.pool.Query(ctx, `SELECT role, content FROM messages
		WHERE chat_id = $1 ORDER BY id DESC LIMIT $2`, chatID, limit)
	if err != nil {
		return nil, fmt.Errorf("чтение истории: %w", err)
	}
	// CollectRows читает все строки и закрывает rows; функция превращает строку в Message.
	msgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Message, error) {
		var m domain.Message
		err := row.Scan(&m.Role, &m.Content)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("чтение истории: %w", err)
	}
	// Переворачиваем: от новых к старым → от старых к новым, как шёл диалог.
	slices.Reverse(msgs)
	return msgs, nil
}

// SaveExchange атомарно сохраняет вопрос и успешный ответ. Если после чтения
// настроек история была очищена (epoch изменился), пара не сохраняется.
// Возвращает true, если пара записана.
func (s *Store) SaveExchange(ctx context.Context, chatID, epoch int64, user, assistant string) (bool, error) {
	saved := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Строка настроек нужна для внешнего ключа messages.chat_id и для epoch.
		if _, err := tx.Exec(ctx, ensureUser, chatID, domain.DefaultMode, domain.DefaultTemperature); err != nil {
			return err
		}
		// FOR UPDATE блокирует строку до конца транзакции: параллельный /reset
		// подождёт, и проверка epoch не устареет между SELECT и INSERT.
		var current int64
		if err := tx.QueryRow(ctx, `SELECT history_epoch FROM user_settings
			WHERE chat_id = $1 FOR UPDATE`, chatID).Scan(&current); err != nil {
			return err
		}
		// Пока модель думала, пользователь сделал /reset или сменил режим — не сохраняем.
		if current != epoch {
			return nil
		}
		// Вопрос и ответ одной командой: id назначаются по порядку, роли чередуются.
		if _, err := tx.Exec(ctx, `INSERT INTO messages (chat_id, role, content)
			VALUES ($1, 'user', $2), ($1, 'assistant', $3)`, chatID, user, assistant); err != nil {
			return err
		}
		saved = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("сохранение истории: %w", err)
	}
	return saved, nil
}
