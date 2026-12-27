// Package assistant связывает настройки пользователя, историю и вызов модели.
// Пакет ничего не знает о Telegram и SQL: зависимости передаются интерфейсами.
//
// Это «бизнес-логика» бота: что именно отправить модели и что сохранить.
// Telegram-слой вызывает методы Service, Service вызывает Store и llm.Completer.
package assistant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"unicode/utf8"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/modes"
	"itmo-tg-ai/internal/trace"
)

// Store — что сервису нужно от хранилища. Реализации: storage.Store (PostgreSQL)
// и assistanttest.MemStore (в памяти, для тестов).
type Store interface {
	GetSettings(ctx context.Context, chatID int64) (domain.Settings, error)
	SetMode(ctx context.Context, chatID int64, mode string) error
	SetTemperature(ctx context.Context, chatID int64, t float64) error
	ResetHistory(ctx context.Context, chatID int64) error
	RecentMessages(ctx context.Context, chatID int64, limit int) ([]domain.Message, error)
	SaveExchange(ctx context.Context, chatID, epoch int64, user, assistant string) (bool, error)
}

// Limits ограничивает историю, передаваемую модели.
type Limits struct {
	MaxMessages int // сколько последних сообщений истории читать
	MaxChars    int // оценочный объём всего запроса в символах: инструкция + примеры + история + вопрос
}

// ErrInvalidTemperature — пользователь ввёл значение не из списка 0.0/0.3/0.7/1.0.
var ErrInvalidTemperature = errors.New("недопустимое значение temperature")

// InputTooLongError — сообщение не помещается в лимит даже без истории.
type InputTooLongError struct{ MaxChars int }

func (e *InputTooLongError) Error() string {
	return fmt.Sprintf("сообщение длиннее допустимых %d символов", e.MaxChars)
}

// Reply — ответ модели для отправки пользователю.
type Reply struct {
	Text      string
	Truncated bool // ответ оборван по лимиту токенов — Telegram-слой добавит пометку
	// Confirm — подготовленное напоминание: Telegram-слой добавит кнопки
	// «Подтвердить» / «Отменить» (ЛР2).
	Confirm *domain.PendingAction
}

// Service — бизнес-логика ассистента.
type Service struct {
	store         Store
	llm           llm.Completer
	limits        Limits
	log           *slog.Logger
	locks         sync.Map // chatID → *sync.Mutex
	agent         *agent   // nil — агент ЛР2 не включён
	supervisor    bool
	traces        trace.Store
	notifications *notifications
}

// NewService собирает сервис из зависимостей. log == nil — логи не пишутся (удобно в тестах).
func NewService(store Store, completer llm.Completer, limits Limits, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{store: store, llm: completer, limits: limits, log: log}
}

// Model — имя модели для /settings.
func (s *Service) Model() string { return s.llm.Model() }

// Settings возвращает настройки и активный режим пользователя.
func (s *Service) Settings(ctx context.Context, chatID int64) (domain.Settings, modes.Mode, error) {
	st, err := s.store.GetSettings(ctx, chatID)
	if err != nil {
		return domain.Settings{}, modes.Mode{}, err
	}
	// Если в БД режим, которого больше нет в коде (удалили), — откатываемся к study.
	mode, ok := modes.Get(st.Mode)
	if !ok {
		mode = modes.Default()
	}
	return st, mode, nil
}

// SwitchMode переключает режим и очищает историю (это делает Store в одной транзакции).
func (s *Service) SwitchMode(ctx context.Context, chatID int64, modeID string) (modes.Mode, error) {
	mode, ok := modes.Get(modeID)
	if !ok {
		return modes.Mode{}, fmt.Errorf("неизвестный режим %q", modeID)
	}
	if err := s.store.SetMode(ctx, chatID, mode.ID); err != nil {
		return modes.Mode{}, err
	}
	return mode, nil
}

// SetTemperature проверяет строку от пользователя и сохраняет значение.
// Некорректное значение отклоняется до обращения к БД и тем более к модели.
func (s *Service) SetTemperature(ctx context.Context, chatID int64, raw string) (float64, error) {
	t, ok := domain.ParseTemperature(raw)
	if !ok {
		return 0, ErrInvalidTemperature
	}
	return t, s.store.SetTemperature(ctx, chatID, t)
}

// Reset очищает историю пользователя (/reset). Режим и temperature остаются.
func (s *Service) Reset(ctx context.Context, chatID int64) error {
	return s.store.ResetHistory(ctx, chatID)
}

// Ask отправляет сообщение модели в контексте активного режима и истории.
// История сохраняется только при успешном ответе.
func (s *Service) Ask(ctx context.Context, chatID int64, text, requestID string) (Reply, error) {
	// Сообщения одного пользователя обрабатываются по очереди, иначе два
	// параллельных запроса прочитают одну историю и сохранят ответы вперемешку.
	unlock := s.lock(chatID)
	defer unlock()

	// 1. Настройки: режим (какую инструкцию взять), temperature и epoch истории.
	st, mode, err := s.Settings(ctx, chatID)
	if err != nil {
		return Reply{}, err
	}

	// 2. Постоянная часть запроса — инструкция и примеры режима. Она и текущий
	// вопрос передаются всегда; на историю остаётся то, что не заняли они.
	fixed := mode.Messages()
	budget := s.limits.MaxChars - countChars(fixed) - utf8.RuneCountInString(text)
	if budget < 0 {
		// Даже без истории не помещаемся — просим сократить, модель не вызываем.
		return Reply{}, &InputTooLongError{MaxChars: s.limits.MaxChars - countChars(fixed)}
	}

	// 3. История: читаем последние MaxMessages и обрезаем по объёму.
	var history []domain.Message
	if s.limits.MaxMessages > 0 {
		history, err = s.store.RecentMessages(ctx, chatID, s.limits.MaxMessages)
		if err != nil {
			return Reply{}, err
		}
	}
	kept := TrimHistory(history, s.limits.MaxMessages, budget)
	if len(kept) < len(history) {
		s.log.Debug("история сокращена", "request_id", requestID,
			"loaded", len(history), "kept", len(kept))
	}

	// 4. Собираем запрос в порядке: system → примеры → история → новый вопрос.
	messages := make([]domain.Message, 0, len(fixed)+len(kept)+1)
	messages = append(messages, fixed...)
	messages = append(messages, kept...)
	messages = append(messages, domain.Message{Role: domain.RoleUser, Content: text})

	// 5. Вызываем модель. При ошибке ничего не сохраняем.
	resp, err := s.llm.Complete(ctx, llm.Request{
		Messages:    messages,
		Temperature: st.Temperature,
		RequestID:   requestID,
	})
	if err != nil {
		return Reply{}, err
	}

	// 6. Сохраняем вопрос и ответ одной парой. Передаём epoch, прочитанный в шаге 1:
	// если за время запроса был /reset, Store не сохранит пару в новую историю.
	saved, err := s.store.SaveExchange(ctx, chatID, st.HistoryEpoch, text, resp.Text)
	if err != nil {
		// Ответ уже получен: отдаём его пользователю, а сбой фиксируем в журнале.
		s.log.Error("не удалось сохранить историю", "request_id", requestID, "error", err)
	} else if !saved {
		s.log.Info("история очищена во время запроса, ответ не сохранён", "request_id", requestID)
	}
	return Reply{Text: resp.Text, Truncated: resp.Truncated}, nil
}

// TrimHistory оставляет самый свежий непрерывный хвост истории, который
// укладывается в maxMessages и maxChars. Хвост начинается с сообщения
// пользователя, чтобы модель не получила ответ без вопроса.
func TrimHistory(history []domain.Message, maxMessages, maxChars int) []domain.Message {
	// Идём с конца (от новых к старым) и расширяем хвост, пока влезает.
	// start — индекс первого оставляемого сообщения; len(history) = ничего не оставили.
	start, chars := len(history), 0
	for i := len(history) - 1; i >= 0; i-- {
		c := utf8.RuneCountInString(history[i].Content)
		// len(history)-i — сколько сообщений будет в хвосте, если взять и это.
		if len(history)-i > maxMessages || chars+c > maxChars {
			break // первое не влезшее — останавливаемся, «дыр» в истории не делаем
		}
		chars += c
		start = i
	}
	// Если хвост начался с ответа ассистента — отбрасываем его: вопрос к нему не влез.
	for start < len(history) && history[start].Role != domain.RoleUser {
		start++
	}
	return history[start:]
}

// countChars — суммарная длина сообщений в символах (рунах, не байтах:
// русская буква — 1 символ, но 2 байта в UTF-8).
func countChars(msgs []domain.Message) int {
	n := 0
	for _, m := range msgs {
		n += utf8.RuneCountInString(m.Content)
	}
	return n
}

// lock берёт мьютекс конкретного пользователя и возвращает функцию разблокировки.
// Разные пользователи друг друга не ждут — у каждого свой мьютекс.
func (s *Service) lock(chatID int64) func() {
	// LoadOrStore атомарно: вернёт существующий мьютекс или сохранит новый.
	v, _ := s.locks.LoadOrStore(chatID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}
