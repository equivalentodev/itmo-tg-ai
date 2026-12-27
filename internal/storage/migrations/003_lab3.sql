ALTER TABLE pending_actions ADD COLUMN schedule_authorized BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE reminders ADD COLUMN missed_at TIMESTAMPTZ;
CREATE INDEX reminders_unprocessed_idx ON reminders (remind_at)
    WHERE sent_at IS NULL AND missed_at IS NULL;

CREATE TABLE notification_preferences (
    actor_id BIGINT PRIMARY KEY,
    destination_chat_id BIGINT NOT NULL,
    briefing_enabled BOOLEAN NOT NULL DEFAULT false,
    city JSONB,
    pending_city JSONB,
    pending_city_id UUID,
    pending_city_expires TIMESTAMPTZ
);

-- A completed LAB2 action came from an authenticated confirmation in a private chat.
INSERT INTO notification_preferences(actor_id,destination_chat_id)
SELECT DISTINCT chat_id,chat_id FROM pending_actions WHERE status='done' AND chat_id>0
ON CONFLICT DO NOTHING;

CREATE TABLE notification_jobs (
    event_id TEXT PRIMARY KEY,
    actor_id BIGINT NOT NULL REFERENCES notification_preferences(actor_id),
    kind TEXT NOT NULL CHECK (kind IN ('daily_briefing', 'reminder_delivery')),
    reminder_id BIGINT REFERENCES reminders(id),
    due_at TIMESTAMPTZ NOT NULL,
    deadline TIMESTAMPTZ NOT NULL,
    next_attempt TIMESTAMPTZ NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 3),
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'sending', 'sent', 'failed', 'missed', 'cancelled')),
    lease_until TIMESTAMPTZ,
    lease_id TEXT,
    body TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    sent_at TIMESTAMPTZ
);
CREATE INDEX notification_jobs_ready_idx ON notification_jobs(next_attempt)
    WHERE status IN ('pending', 'sending');

CREATE TABLE agent_traces (
    id UUID PRIMARY KEY,
    request_id TEXT NOT NULL,
    actor_id BIGINT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX agent_traces_owner_idx ON agent_traces (actor_id, started_at DESC, id);
CREATE TABLE agent_spans (
    trace_id UUID NOT NULL REFERENCES agent_traces(id) ON DELETE CASCADE,
    id UUID NOT NULL,
    parent_id UUID,
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ NOT NULL,
    component TEXT NOT NULL,
    operation TEXT NOT NULL,
    status TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    model_name TEXT NOT NULL,
    route TEXT NOT NULL DEFAULT '',
    confidence DOUBLE PRECISION CHECK (confidence BETWEEN 0 AND 1),
    input_tokens INTEGER,
    output_tokens INTEGER,
    error_code TEXT NOT NULL,
    PRIMARY KEY (trace_id, id)
);
