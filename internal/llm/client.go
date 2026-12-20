// Package llm — клиент OpenAI-совместимого Chat Completions API.
//
// Отправляет POST {LLM_BASE_URL}/chat/completions, разбирает ответ и превращает
// любые сбои в *Error с понятным классом (тайм-аут, недоступность, 429 ...).
// Работает с OpenAI, OpenRouter, DeepSeek, Ollama и другими совместимыми сервисами.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"itmo-tg-ai/internal/domain"
)

// Request — что отправить модели.
type Request struct {
	Messages    []domain.Message // инструкция + примеры + история + текущий вопрос
	Temperature float64
	RequestID   string // случайный ID для связывания записей в логе
	// Tools — схемы инструментов для нативного tool calling (ЛР2). Пусто — обычный ответ.
	Tools []Tool
}

// Tool — описание функции для модели. Parameters — JSON Schema аргументов,
// полученная от MCP-сервера (tools/list), без изменений.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Usage — расход токенов, который сообщает API (нужен для эксперимента и логов).
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Response — успешный ответ модели.
type Response struct {
	Text string
	// ToolCalls — структурированные вызовы инструментов из поля tool_calls.
	// Решение модели берётся только отсюда, а не из текста ответа.
	ToolCalls []domain.ToolCall
	// Truncated — модель остановилась по лимиту выходных токенов.
	Truncated bool
	Usage     Usage
}

// Completer — граница с внешним сервисом; в тестах подменяется заглушкой.
// Сервис assistant зависит от этого интерфейса, а не от конкретного Client.
type Completer interface {
	Complete(ctx context.Context, req Request) (Response, error)
	Model() string
}

// ErrorKind — класс ошибки. По нему Telegram-слой выбирает текст для пользователя.
type ErrorKind string

const (
	ErrTimeout     ErrorKind = "timeout"      // модель не ответила за LLM_TIMEOUT_SECONDS
	ErrUnavailable ErrorKind = "unavailable"  // сеть недоступна или сервис вернул 5xx
	ErrRateLimit   ErrorKind = "rate_limit"   // 429: слишком много запросов
	ErrConfig      ErrorKind = "config"       // 4xx: неверный ключ, модель или параметр
	ErrBadResponse ErrorKind = "bad_response" // ответ не в формате Chat Completions
	ErrEmpty       ErrorKind = "empty"        // формат верный, но текста нет
)

// Error не содержит ни ключа, ни текста запроса — только класс ошибки и HTTP-статус.
type Error struct {
	Kind   ErrorKind
	Status int // HTTP-статус, если ответ был; 0 — если до ответа не дошло
	// RetryAfter — пауза, которую запросил сервис (заголовок Retry-After при 429).
	RetryAfter time.Duration
	cause      error // исходная ошибка для логов (без секретов)
}

// Error формирует текст для лога: "llm: rate_limit (HTTP 429)".
func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("llm: %s (HTTP %d)", e.Kind, e.Status)
	}
	if e.cause != nil {
		return fmt.Sprintf("llm: %s: %v", e.Kind, e.cause)
	}
	return "llm: " + string(e.Kind)
}

// Unwrap позволяет errors.Is/As заглянуть в исходную ошибку.
func (e *Error) Unwrap() error { return e.cause }

// Temporary — ошибки, для которых допустим ограниченный автоматический повтор.
// Ошибку настройки (неверный ключ) повторять бессмысленно — ответ будет тем же.
func (e *Error) Temporary() bool {
	return e.Kind == ErrTimeout || e.Kind == ErrUnavailable || e.Kind == ErrRateLimit
}

// Options — параметры клиента (заполняются из config.Config в main.go).
type Options struct {
	BaseURL         string
	APIKey          string
	Model           string
	ProxyURL        string
	Timeout         time.Duration
	MaxOutputTokens int
	MaxRetries      int
	Logger          *slog.Logger
}

// Client — реализация Completer поверх net/http.
type Client struct {
	opts Options
	http *http.Client
	// sleep подменяется в тестах, чтобы не ждать паузу между повторами.
	sleep func(context.Context, time.Duration) error
}

// New создаёт клиента. Сетевых запросов не делает — только готовит HTTP-клиент.
func New(opts Options) (*Client, error) {
	// Копия стандартного транспорта (пул соединений, тайм-ауты TLS и т. п.).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // системный HTTP_PROXY не используем неявно
	if opts.ProxyURL != "" {
		u, err := url.Parse(opts.ProxyURL)
		if err != nil {
			return nil, errors.New("llm: некорректный LLM_PROXY_URL")
		}
		transport.Proxy = http.ProxyURL(u) // http:// и socks5:// поддерживаются из коробки
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler) // логгер, который ничего не пишет
	}
	return &Client{
		opts: opts,
		// Тайм-аут не задаём здесь: он ставится на каждую попытку через context в once.
		http:  &http.Client{Transport: transport},
		sleep: sleepCtx,
	}, nil
}

// Model возвращает имя модели (показывается в /settings).
func (c *Client) Model() string { return c.opts.Model }

// Complete отправляет запрос модели. При временной ошибке повторяет до MaxRetries раз
// с паузой; при прочих ошибках или отмене ctx сразу возвращает ошибку.
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	var lastErr error
	// attempt = 0 — первая попытка, 1..MaxRetries — повторы.
	for attempt := 0; attempt <= c.opts.MaxRetries; attempt++ {
		if attempt > 0 {
			// Пауза перед повтором. Прерывается, если ctx отменён (Ctrl+C или тайм-аут ответа).
			if err := c.sleep(ctx, retryDelay(lastErr, attempt)); err != nil {
				break
			}
		}
		started := time.Now()
		// В лог — только метаданные: ни текста сообщений, ни ключа.
		c.opts.Logger.Info("llm: запрос", "request_id", req.RequestID, "model", c.opts.Model,
			"attempt", attempt+1, "temperature", req.Temperature, "messages", len(req.Messages))
		resp, err := c.once(ctx, req)
		elapsed := time.Since(started).Round(time.Millisecond)
		if err == nil {
			c.opts.Logger.Info("llm: ответ получен", "request_id", req.RequestID, "model", c.opts.Model,
				"duration", elapsed, "truncated", resp.Truncated,
				"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens)
			return resp, nil
		}
		c.opts.Logger.Warn("llm: ошибка", "request_id", req.RequestID, "model", c.opts.Model,
			"duration", elapsed, "error", err)
		lastErr = err
		// Повторяем только временные ошибки и только если ctx ещё жив.
		var llmErr *Error
		if !errors.As(err, &llmErr) || !llmErr.Temporary() || ctx.Err() != nil {
			break
		}
	}
	return Response{}, lastErr
}

// Структуры ниже повторяют JSON-формат Chat Completions API.

// chatMessage — сообщение в теле запроса: {"role": "user", "content": "..."}.
// У ответа модели с вызовом инструмента content может быть null, у результата
// инструмента (role=tool) есть tool_call_id.
type chatMessage struct {
	Role       string         `json:"role"`
	Content    *string        `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// chatToolCall — вызов функции в формате Chat Completions.
type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // всегда "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON-объект строкой
	} `json:"function"`
}

// chatTool — описание функции в запросе.
type chatTool struct {
	Type     string `json:"type"` // "function"
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// chatRequest — тело POST /chat/completions.
type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"` // без omitempty: 0.0 тоже должна уйти в запрос
	MaxTokens   int           `json:"max_tokens"`
	Tools       []chatTool    `json:"tools,omitempty"`
	ToolChoice  string        `json:"tool_choice,omitempty"` // "auto": модель сама решает, нужен ли инструмент
}

// chatResponse — нужные нам поля ответа. Лишние поля JSON просто игнорируются.
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   *string        `json:"content"` // указатель: отличаем null от пустой строки
			ToolCalls []chatToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"` // "stop" — закончил сам, "length" — упёрся в лимит
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

// once — одна попытка запроса без повторов.
func (c *Client) once(ctx context.Context, req Request) (Response, error) {
	// Тайм-аут на эту попытку. Когда он истечёт, HTTP-запрос оборвётся сам.
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()

	// 1. Собираем тело запроса.
	body := chatRequest{
		Model:       c.opts.Model,
		Temperature: req.Temperature,
		MaxTokens:   c.opts.MaxOutputTokens,
	}
	for _, m := range req.Messages {
		cm := chatMessage{Role: string(m.Role), ToolCallID: m.ToolCallID}
		content := m.Content
		// У сообщения с вызовами инструментов текст может отсутствовать (null).
		if content != "" || len(m.ToolCalls) == 0 {
			cm.Content = &content
		}
		for _, tc := range m.ToolCalls {
			var c chatToolCall
			c.ID, c.Type, c.Function.Name, c.Function.Arguments = tc.ID, "function", tc.Name, tc.Arguments
			cm.ToolCalls = append(cm.ToolCalls, c)
		}
		body.Messages = append(body.Messages, cm)
	}
	for _, t := range req.Tools {
		var ct chatTool
		ct.Type, ct.Function.Name, ct.Function.Description, ct.Function.Parameters = "function", t.Name, t.Description, t.Parameters
		body.Tools = append(body.Tools, ct)
	}
	if len(body.Tools) > 0 {
		body.ToolChoice = "auto"
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, &Error{Kind: ErrConfig, cause: err}
	}

	// 2. HTTP-запрос. Ключ — только в заголовке Authorization, не в адресе.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.opts.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return Response{}, &Error{Kind: ErrConfig, cause: errors.New("некорректный LLM_BASE_URL")}
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.opts.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")

	// 3. Отправляем. Ошибка здесь — ответа нет вообще (сеть, DNS, тайм-аут).
	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return Response{}, &Error{Kind: ErrTimeout}
		}
		// Отмена сверху (Ctrl+C) — не ошибка сервиса, возвращаем как есть.
		if errors.Is(err, context.Canceled) {
			return Response{}, err
		}
		// Текст сетевой ошибки содержит только адрес API, без ключа.
		return Response{}, &Error{Kind: ErrUnavailable, cause: errors.Unwrap(err)}
	}
	defer httpResp.Body.Close()

	// 4. Читаем тело (не больше 4 МБ — защита от неожиданно огромного ответа).
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return Response{}, &Error{Kind: ErrTimeout}
		}
		return Response{}, &Error{Kind: ErrUnavailable, cause: err}
	}

	// 5. Классифицируем HTTP-статус.
	switch s := httpResp.StatusCode; {
	case s == http.StatusTooManyRequests:
		return Response{}, &Error{Kind: ErrRateLimit, Status: s, RetryAfter: parseRetryAfter(httpResp.Header.Get("Retry-After"))}
	case s == http.StatusRequestTimeout || s == http.StatusGatewayTimeout:
		return Response{}, &Error{Kind: ErrTimeout, Status: s}
	case s >= 500:
		return Response{}, &Error{Kind: ErrUnavailable, Status: s}
	case s >= 400:
		// 401/403 — ключ, 404 — имя модели, 400 — неподдерживаемый параметр.
		return Response{}, &Error{Kind: ErrConfig, Status: s}
	}

	// 6. Разбираем JSON и достаём текст первого варианта ответа.
	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return Response{}, &Error{Kind: ErrBadResponse, cause: errors.New("ответ не соответствует формату Chat Completions")}
	}
	choice := parsed.Choices[0]
	text := ""
	if choice.Message.Content != nil {
		text = strings.TrimSpace(*choice.Message.Content)
	}
	var calls []domain.ToolCall
	for _, tc := range choice.Message.ToolCalls {
		if tc.Function.Name == "" {
			return Response{}, &Error{Kind: ErrBadResponse, cause: errors.New("tool_call без имени функции")}
		}
		calls = append(calls, domain.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	// Пустой ответ (например, модель потратила все токены на рассуждения) — ошибка,
	// пустое сообщение пользователю не отправляем. Вызов инструмента без текста — норма.
	if text == "" && len(calls) == 0 {
		return Response{}, &Error{Kind: ErrEmpty, cause: fmt.Errorf("finish_reason=%q", choice.FinishReason)}
	}
	return Response{Text: text, ToolCalls: calls, Truncated: choice.FinishReason == "length", Usage: parsed.Usage}, nil
}

// Максимальная пауза перед повтором: дольше пользователь ждать не должен.
const maxRetryDelay = 15 * time.Second

// retryDelay: при 429 перегруженному сервису нужна пауза в несколько секунд
// (или столько, сколько он попросил), для прочих временных ошибок хватает секунды.
func retryDelay(lastErr error, attempt int) time.Duration {
	delay := time.Duration(attempt) * time.Second
	var llmErr *Error
	if errors.As(lastErr, &llmErr) && llmErr.Kind == ErrRateLimit {
		delay = max(llmErr.RetryAfter, time.Duration(attempt)*3*time.Second)
	}
	return min(delay, maxRetryDelay)
}

// parseRetryAfter читает заголовок Retry-After в секундах ("7" → 7s).
// Формат с датой не поддерживаем — тогда 0 и используется пауза по умолчанию.
func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

// isTimeout — сетевая ошибка, которая сама сообщает, что это тайм-аут.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// sleepCtx ждёт d или отмены ctx — что наступит раньше.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
