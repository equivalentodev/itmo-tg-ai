// Package assistanttest содержит тестовые заглушки хранилища и модели.
package assistanttest

import (
	"context"
	"sync"
	"time"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
)

// MemStore повторяет контракт storage.Store в памяти.
// Нужен, чтобы тестировать сервис и обработчик без PostgreSQL.
type MemStore struct {
	mu       sync.Mutex // обработчики в тестах могут работать параллельно
	settings map[int64]domain.Settings
	history  map[int64][]domain.Message
}

// NewMemStore создаёт пустое хранилище.
func NewMemStore() *MemStore {
	return &MemStore{settings: map[int64]domain.Settings{}, history: map[int64][]domain.Message{}}
}

// get — настройки пользователя или значения по умолчанию (вызывать под mu).
func (s *MemStore) get(chatID int64) domain.Settings {
	if st, ok := s.settings[chatID]; ok {
		return st
	}
	return domain.Settings{Mode: domain.DefaultMode, Temperature: domain.DefaultTemperature}
}

// Методы ниже повторяют поведение storage.Store, включая history_epoch.

func (s *MemStore) GetSettings(_ context.Context, chatID int64) (domain.Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(chatID), nil
}

func (s *MemStore) SetMode(_ context.Context, chatID int64, mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.get(chatID)
	st.Mode, st.HistoryEpoch = mode, st.HistoryEpoch+1
	s.settings[chatID] = st
	delete(s.history, chatID)
	return nil
}

func (s *MemStore) SetTemperature(_ context.Context, chatID int64, t float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.get(chatID)
	st.Temperature = t
	s.settings[chatID] = st
	return nil
}

func (s *MemStore) ResetHistory(_ context.Context, chatID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.get(chatID)
	st.HistoryEpoch++
	s.settings[chatID] = st
	delete(s.history, chatID)
	return nil
}

func (s *MemStore) RecentMessages(_ context.Context, chatID int64, limit int) ([]domain.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.history[chatID]
	if len(h) > limit {
		h = h[len(h)-limit:]
	}
	return append([]domain.Message(nil), h...), nil
}

func (s *MemStore) SaveExchange(_ context.Context, chatID, epoch int64, user, assistant string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.get(chatID).HistoryEpoch != epoch {
		return false, nil
	}
	s.history[chatID] = append(s.history[chatID],
		domain.Message{Role: domain.RoleUser, Content: user},
		domain.Message{Role: domain.RoleAssistant, Content: assistant})
	return true, nil
}

// History — текущая история пользователя (копия).
func (s *MemStore) History(chatID int64) []domain.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Message(nil), s.history[chatID]...)
}

// Seed заменяет историю пользователя заданными сообщениями.
func (s *MemStore) Seed(chatID int64, msgs ...domain.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history[chatID] = append([]domain.Message(nil), msgs...)
}

// FakeLLM записывает запросы и возвращает заранее заданный ответ или ошибку.
// Тест задаёт Reply, чтобы управлять ответом, и проверяет Requests —
// что именно сервис отправил модели (роли, порядок, temperature).
type FakeLLM struct {
	mu       sync.Mutex
	Requests []llm.Request
	Reply    func(req llm.Request) (llm.Response, error)
}

func (f *FakeLLM) Model() string { return "test-model" }

func (f *FakeLLM) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	f.mu.Unlock()
	if f.Reply == nil {
		return llm.Response{Text: "ответ модели"}, nil
	}
	return f.Reply(req)
}

// Calls — сколько раз вызывали модель.
func (f *FakeLLM) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Requests)
}

// Last — последний запрос к модели.
func (f *FakeLLM) Last() llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Requests[len(f.Requests)-1]
}

// User и Assistant — короткие конструкторы сообщений для тестов.
func User(s string) domain.Message { return domain.Message{Role: domain.RoleUser, Content: s} }
func Assistant(s string) domain.Message {
	return domain.Message{Role: domain.RoleAssistant, Content: s}
}

// ---- ЛР2: часовой пояс, подготовленные действия, аудит ----

// AgentMem повторяет контракт storage-методов ЛР2 в памяти.
// Для проверки конкурентных сценариев используются интеграционные тесты на PostgreSQL.
type AgentMem struct {
	mu      sync.Mutex
	Now     func() time.Time
	zones   map[int64]string
	pending map[string]*domain.PendingAction
	audit   []domain.AuditEvent
}

// NewAgentMem — пустое хранилище с часами now.
func NewAgentMem(now func() time.Time) *AgentMem {
	return &AgentMem{Now: now, zones: map[int64]string{}, pending: map[string]*domain.PendingAction{}}
}

func (m *AgentMem) GetTimezone(_ context.Context, chatID int64) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.zones[chatID], nil
}

func (m *AgentMem) SetTimezone(_ context.Context, chatID int64, tz string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zones[chatID] = tz
	return nil
}

func (m *AgentMem) CreatePending(_ context.Context, a domain.PendingAction, ttl time.Duration) (domain.PendingAction, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.pending {
		if p.ChatID == a.ChatID && p.SourceUpdateID == a.SourceUpdateID {
			return *p, false, nil
		}
	}
	for _, p := range m.pending {
		if p.ChatID == a.ChatID && p.Status == domain.ActionPending {
			p.Status = domain.ActionSuperseded
		}
	}
	a.Status, a.ExpiresAt = domain.ActionPending, m.Now().Add(ttl)
	m.pending[a.ID] = &a
	return a, true, nil
}

func (m *AgentMem) stateErr(chatID int64, id string) error {
	p, ok := m.pending[id]
	if !ok || p.ChatID != chatID {
		return &domain.ActionStateError{}
	}
	if p.Status == domain.ActionPending && !m.Now().Before(p.ExpiresAt) {
		p.Status = domain.ActionExpired
	}
	return &domain.ActionStateError{Status: p.Status, ReminderID: p.ReminderID}
}

func (m *AgentMem) ClaimPending(_ context.Context, chatID int64, id string) (domain.PendingAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[id]
	if ok && p.ChatID == chatID && p.Status == domain.ActionPending && m.Now().Before(p.ExpiresAt) {
		p.Status = domain.ActionExecuting
		return *p, nil
	}
	return domain.PendingAction{}, m.stateErr(chatID, id)
}

func (m *AgentMem) CancelPending(_ context.Context, chatID int64, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[id]
	if ok && p.ChatID == chatID && p.Status == domain.ActionPending && m.Now().Before(p.ExpiresAt) {
		p.Status = domain.ActionCancelled
		return nil
	}
	return m.stateErr(chatID, id)
}

func (m *AgentMem) CompletePending(_ context.Context, id string, reminderID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pending[id]; ok && p.Status == domain.ActionExecuting {
		p.Status, p.ReminderID = domain.ActionDone, reminderID
	}
	return nil
}

func (m *AgentMem) ReleasePending(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pending[id]; ok && p.Status == domain.ActionExecuting {
		p.Status = domain.ActionPending
	}
	return nil
}

func (m *AgentMem) AddAudit(_ context.Context, e domain.AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = append(m.audit, e)
	return nil
}

func (m *AgentMem) LastAudit(_ context.Context, chatID int64) (domain.AuditEvent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.audit) - 1; i >= 0; i-- {
		if m.audit[i].ChatID == chatID {
			return m.audit[i], true, nil
		}
	}
	return domain.AuditEvent{}, false, nil
}

// Pending — все подготовленные действия пользователя (копии).
func (m *AgentMem) Pending(chatID int64) []domain.PendingAction {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.PendingAction
	for _, p := range m.pending {
		if p.ChatID == chatID {
			out = append(out, *p)
		}
	}
	return out
}

// ToolCall — ответ модели с одним вызовом инструмента (для сценариев FakeLLM).
func ToolCall(name, args string) llm.Response {
	return llm.Response{ToolCalls: []domain.ToolCall{{ID: "call_" + name, Name: name, Arguments: args}}}
}

// Script — FakeLLM.Reply, который по очереди возвращает заданные ответы.
func Script(responses ...llm.Response) func(llm.Request) (llm.Response, error) {
	var mu sync.Mutex
	i := 0
	return func(llm.Request) (llm.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(responses) {
			return llm.Response{Text: "итоговый ответ"}, nil
		}
		r := responses[i]
		i++
		return r, nil
	}
}
