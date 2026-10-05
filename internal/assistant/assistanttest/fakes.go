// Package assistanttest содержит тестовые заглушки хранилища и модели.
package assistanttest

import (
	"context"
	"sync"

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
