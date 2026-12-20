-- ЛР2: часовой пояс, подготовленные действия, напоминания и аудит агента.

-- IANA-имя зоны (Europe/Moscow). NULL — пользователь ещё не задал зону.
ALTER TABLE user_settings ADD COLUMN timezone TEXT;

-- Подготовленное напоминание, ожидающее подтверждения кнопкой.
-- UNIQUE (chat_id, source_update_id): повторная доставка того же Telegram update
-- не создаёт вторую операцию.
CREATE TABLE pending_actions (
    id               UUID PRIMARY KEY,
    chat_id          BIGINT NOT NULL,
    source_update_id BIGINT NOT NULL,
    kind             TEXT NOT NULL CHECK (kind IN ('add_reminder')),
    text             TEXT NOT NULL CHECK (char_length(text) BETWEEN 1 AND 500),
    remind_at        TIMESTAMPTZ NOT NULL,
    timezone         TEXT NOT NULL,
    status           TEXT NOT NULL CHECK (status IN
                        ('pending', 'executing', 'done', 'cancelled', 'expired', 'superseded')),
    reminder_id      BIGINT,
    expires_at       TIMESTAMPTZ NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (chat_id, source_update_id)
);

CREATE INDEX pending_actions_chat_status_idx ON pending_actions (chat_id, status);

-- Напоминания. Пишет только MCP-сервер (инструмент add_reminder).
-- action_key = id подтверждённого действия: повторный вызов не создаёт дубликат.
-- Отправка в назначенное время появится в ЛР3 (sent_at).
CREATE TABLE reminders (
    id         BIGSERIAL PRIMARY KEY,
    chat_id    BIGINT NOT NULL,
    action_key TEXT NOT NULL UNIQUE,
    text       TEXT NOT NULL CHECK (char_length(text) BETWEEN 1 AND 500),
    remind_at  TIMESTAMPTZ NOT NULL,
    timezone   TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at    TIMESTAMPTZ
);

CREATE INDEX reminders_chat_id_idx ON reminders (chat_id, remind_at);

-- Краткий аудит решений агента: из него /why берёт последнюю запись.
-- Только безопасное резюме аргументов, без текста запроса и промптов.
CREATE TABLE agent_audit (
    id           BIGSERIAL PRIMARY KEY,
    chat_id      BIGINT NOT NULL,
    request_id   TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    action       TEXT NOT NULL CHECK (action IN ('respond', 'clarify', 'call_tool', 'limit', 'error')),
    tool_name    TEXT,
    args_summary TEXT NOT NULL DEFAULT '',
    validation   TEXT NOT NULL,
    execution    TEXT NOT NULL,
    reason       TEXT NOT NULL DEFAULT '',
    duration_ms  INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX agent_audit_chat_id_idx ON agent_audit (chat_id, id DESC);
