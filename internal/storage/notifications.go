package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"itmo-tg-ai/internal/domain"
)

func (s *Store) RememberPrivateChat(ctx context.Context, actor, destination int64) error {
	if actor <= 0 || destination <= 0 || actor != destination {
		return errors.New("неверный адрес личного чата")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO notification_preferences(actor_id,destination_chat_id)
		VALUES($1,$2) ON CONFLICT (actor_id) DO NOTHING`, actor, destination)
	return err
}

const settingsFields = `p.actor_id,p.destination_chat_id,COALESCE(u.timezone,''),p.city,p.briefing_enabled`
const settingsJoin = ` FROM notification_preferences p LEFT JOIN user_settings u ON u.chat_id=p.actor_id `

func notificationSettings(row pgx.Row) (domain.NotificationSettings, error) {
	var v domain.NotificationSettings
	var raw []byte
	err := row.Scan(&v.ActorID, &v.DestinationChatID, &v.Timezone, &raw, &v.BriefingEnabled)
	if err == nil && len(raw) != 0 {
		err = json.Unmarshal(raw, &v.City)
	}
	return v, err
}

func (s *Store) NotificationSettings(ctx context.Context, actor int64) (domain.NotificationSettings, error) {
	v, err := notificationSettings(s.pool.QueryRow(ctx, "SELECT "+settingsFields+settingsJoin+"WHERE p.actor_id=$1", actor))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NotificationSettings{ActorID: actor}, nil
	}
	return v, err
}

func (s *Store) ProposeCity(ctx context.Context, actor int64, city domain.City, id string, expires time.Time) error {
	raw, err := json.Marshal(city)
	if err != nil {
		return err
	}
	cmd, err := s.pool.Exec(ctx, `UPDATE notification_preferences
		SET pending_city=$2,pending_city_id=$3,pending_city_expires=$4 WHERE actor_id=$1`, actor, raw, id, expires)
	if err == nil && cmd.RowsAffected() == 0 {
		return errors.New("личный чат отсутствует")
	}
	return err
}

func (s *Store) ResolveCity(ctx context.Context, actor int64, id string, accept bool, now time.Time) (bool, error) {
	cmd, err := s.pool.Exec(ctx, `UPDATE notification_preferences
		SET city=CASE WHEN $3 THEN pending_city ELSE city END,
			pending_city=NULL,pending_city_id=NULL,pending_city_expires=NULL
		WHERE actor_id=$1 AND pending_city_id::text=$2 AND pending_city_expires>$4`, actor, id, accept, now)
	return cmd.RowsAffected() == 1, err
}

func (s *Store) SetBriefing(ctx context.Context, actor int64, enabled bool) (bool, error) {
	cmd, err := s.pool.Exec(ctx, `UPDATE notification_preferences p SET briefing_enabled=$2
		WHERE p.actor_id=$1 AND (NOT $2 OR (p.city IS NOT NULL AND EXISTS (
			SELECT 1 FROM user_settings u WHERE u.chat_id=$1 AND u.timezone IS NOT NULL AND u.timezone<>'')))`, actor, enabled)
	return cmd.RowsAffected() == 1, err
}

func (s *Store) BriefingUsers(ctx context.Context) ([]domain.NotificationSettings, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+settingsFields+settingsJoin+"WHERE p.briefing_enabled AND p.city IS NOT NULL AND u.timezone IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.NotificationSettings
	for rows.Next() {
		v, err := notificationSettings(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) PrepareReminders(ctx context.Context, now time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO notification_jobs(event_id,actor_id,kind,reminder_id,due_at,deadline,next_attempt,body)
			SELECT 'reminder:'||r.id,r.chat_id,'reminder_delivery',r.id,r.remind_at,r.remind_at+interval '15 minutes',r.remind_at,r.text
			FROM reminders r JOIN notification_preferences p ON p.actor_id=r.chat_id
			WHERE r.sent_at IS NULL AND r.missed_at IS NULL AND r.remind_at <= $1::timestamptz AND r.remind_at >= $1::timestamptz-interval '15 minutes'
			ON CONFLICT (event_id) DO NOTHING`, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE reminders r SET missed_at=$1
			WHERE r.sent_at IS NULL AND r.missed_at IS NULL AND r.remind_at < $1::timestamptz-interval '15 minutes'
			AND NOT EXISTS (SELECT 1 FROM notification_jobs j WHERE j.reminder_id=r.id AND
				(j.status='sent' OR j.status='failed' OR (j.status='sending' AND j.lease_until>$1)))`, now)
		return err
	})
}

func (s *Store) PrepareBriefing(ctx context.Context, actor int64, date string, due time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO notification_jobs(event_id,actor_id,kind,due_at,deadline,next_attempt)
		SELECT 'briefing:'||actor_id||':'||$2,actor_id,'daily_briefing',$3::timestamptz,$3::timestamptz+interval '1 hour',$3::timestamptz
		FROM notification_preferences WHERE actor_id=$1 AND briefing_enabled AND city IS NOT NULL
		ON CONFLICT (event_id) DO NOTHING`, actor, date, due)
	return err
}

func (s *Store) ClaimNotification(ctx context.Context, now time.Time, leaseID string) (domain.NotificationJob, bool, error) {
	// Завершённые попытки и окончательно пропущенные события больше не занимают очередь.
	_, err := s.pool.Exec(ctx, `UPDATE notification_jobs SET
		status=CASE WHEN deadline<$1 THEN 'missed' ELSE 'failed' END,
		error_code=CASE WHEN deadline<$1 THEN 'deadline' ELSE 'attempts_exhausted' END, body='',lease_id=NULL,lease_until=NULL
		WHERE (status='pending' OR (status='sending' AND lease_until<=$1))
		AND (deadline<$1 OR attempts>=3)`, now)
	if err != nil {
		return domain.NotificationJob{}, false, err
	}
	var v domain.NotificationJob
	err = s.pool.QueryRow(ctx, `WITH next AS (
			SELECT event_id FROM notification_jobs
			WHERE (status='pending' OR (status='sending' AND lease_until<=$1))
				AND next_attempt<=$1 AND due_at<=$1 AND deadline>=$1 AND attempts<3
			ORDER BY next_attempt,event_id LIMIT 1 FOR UPDATE SKIP LOCKED
		) UPDATE notification_jobs j SET status='sending',lease_until=$1::timestamptz+interval '90 seconds',lease_id=$2
		FROM next WHERE j.event_id=next.event_id
		RETURNING j.event_id,j.lease_id,j.body,j.kind,j.actor_id,COALESCE(j.reminder_id,0),j.due_at,j.deadline,j.attempts`, now, leaseID).
		Scan(&v.EventID, &v.LeaseID, &v.Body, &v.Kind, &v.ActorID, &v.ReminderID, &v.DueAt, &v.Deadline, &v.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, err
}

func (s *Store) BeginNotificationSend(ctx context.Context, j domain.NotificationJob, body string, now time.Time, settings domain.NotificationSettings) (int64, bool, error) {
	// Пункт назначения читается только из доверенной записи. Согласие проверяется перед каждой попыткой.
	raw, err := json.Marshal(settings.City)
	if err != nil {
		return 0, false, err
	}
	var destination int64
	err = s.pool.QueryRow(ctx, `UPDATE notification_jobs j SET attempts=j.attempts+1,body=$3
		FROM notification_preferences p WHERE j.event_id=$1 AND j.lease_id=$2 AND j.status='sending'
		AND j.deadline >= $4 AND j.lease_until>$4 AND j.attempts<3 AND p.actor_id=j.actor_id
		AND (j.kind='reminder_delivery' OR (p.briefing_enabled AND p.city=$6 AND EXISTS (
			SELECT 1 FROM user_settings u WHERE u.chat_id=p.actor_id AND u.timezone=$5)))
		RETURNING p.destination_chat_id`, j.EventID, j.LeaseID, body, now,
		settings.Timezone, raw).Scan(&destination)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return destination, err == nil, err
}

func (s *Store) FinishNotification(ctx context.Context, j domain.NotificationJob, status, code string, now, next time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		cmd, err := tx.Exec(ctx, `UPDATE notification_jobs SET status=$3,error_code=$4,
			next_attempt=$6,lease_id=NULL,lease_until=NULL,body=CASE WHEN $3='pending' THEN body ELSE '' END,
			sent_at=CASE WHEN $3='sent' THEN $5 ELSE sent_at END
			WHERE event_id=$1 AND lease_id=$2 AND status='sending'`, j.EventID, j.LeaseID, status, code, now, next)
		if err != nil || cmd.RowsAffected() == 0 || j.ReminderID == 0 {
			return err
		}
		if status == "sent" {
			_, err = tx.Exec(ctx, "UPDATE reminders SET sent_at=$2 WHERE id=$1", j.ReminderID, now)
		}
		if status == "missed" {
			_, err = tx.Exec(ctx, "UPDATE reminders SET missed_at=$2 WHERE id=$1", j.ReminderID, now)
		}
		return err
	})
}

func (s *Store) DayReminders(ctx context.Context, actor int64, start, end time.Time) ([]domain.Reminder, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,text,remind_at FROM reminders WHERE chat_id=$1 AND remind_at >= $2 AND remind_at < $3
		ORDER BY remind_at,id LIMIT 20`, actor, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reminders []domain.Reminder
	for rows.Next() {
		var r domain.Reminder
		if err := rows.Scan(&r.ID, &r.Text, &r.RemindAt); err != nil {
			return nil, err
		}
		reminders = append(reminders, r)
	}
	return reminders, rows.Err()
}
