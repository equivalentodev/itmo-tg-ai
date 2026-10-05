-- Настройки пользователя: активный режим и temperature.
-- history_epoch увеличивается при /reset и смене режима: ответ модели, полученный
-- до очистки, не попадёт в новую историю.
CREATE TABLE user_settings (
    chat_id       BIGINT PRIMARY KEY,
    mode          TEXT NOT NULL,
    temperature   DOUBLE PRECISION NOT NULL CHECK (temperature IN (0.0, 0.3, 0.7, 1.0)),
    history_epoch BIGINT NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- История диалога. Порядок задаётся id, роль — только user или assistant:
-- системные инструкции в историю не пишутся.
CREATE TABLE messages (
    id         BIGSERIAL PRIMARY KEY,
    chat_id    BIGINT NOT NULL REFERENCES user_settings (chat_id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    content    TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX messages_chat_id_id_idx ON messages (chat_id, id);
