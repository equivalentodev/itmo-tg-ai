package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"itmo-tg-ai/internal/domain"
)

const testKey = "sk-test-secret-key-123"

func newTestClient(t *testing.T, url string, timeout time.Duration, retries int) *Client {
	t.Helper()
	c, err := New(Options{BaseURL: url, APIKey: testKey, Model: "m-1", Timeout: timeout,
		MaxOutputTokens: 256, MaxRetries: retries})
	if err != nil {
		t.Fatal(err)
	}
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

var req = Request{
	Messages: []domain.Message{
		{Role: domain.RoleSystem, Content: "инструкция"},
		{Role: domain.RoleUser, Content: "вопрос"},
	},
	Temperature: 0.3,
	RequestID:   "r1",
}

func TestCompleteSendsModelMessagesAndParams(t *testing.T) {
	// Arrange
	var got chatRequest
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"  ответ  "},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
	}))
	defer srv.Close()

	// Act
	resp, err := newTestClient(t, srv.URL+"/v1", time.Second, 0).Complete(context.Background(), req)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "ответ" || resp.Truncated || resp.Usage.TotalTokens != 13 {
		t.Errorf("resp = %+v", resp)
	}
	if path != "/v1/chat/completions" || auth != "Bearer "+testKey {
		t.Errorf("path=%q auth=%q", path, auth)
	}
	if got.Model != "m-1" || got.Temperature != 0.3 || got.MaxTokens != 256 || len(got.Messages) != 2 ||
		got.Messages[0].Role != "system" || *got.Messages[0].Content != "инструкция" ||
		got.Messages[1].Role != "user" || *got.Messages[1].Content != "вопрос" ||
		got.Tools != nil || got.ToolChoice != "" {
		t.Errorf("тело запроса = %+v", got)
	}
}

func TestCompleteZeroTemperatureIsSentExplicitly(t *testing.T) {
	var raw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	r := req
	r.Temperature = 0

	_, err := newTestClient(t, srv.URL, time.Second, 0).Complete(context.Background(), r)

	if err != nil || !strings.Contains(raw, `"temperature":0`) {
		t.Errorf("temperature 0 должна передаваться явно: %s, %v", raw, err)
	}
}

func TestCompleteMarksTruncatedAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"обрыв"},"finish_reason":"length"}]}`)
	}))
	defer srv.Close()

	resp, err := newTestClient(t, srv.URL, time.Second, 0).Complete(context.Background(), req)

	if err != nil || !resp.Truncated {
		t.Errorf("resp=%+v err=%v", resp, err)
	}
}

func TestCompleteErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		delay   time.Duration
		want    ErrorKind
		retries int
		calls   int32
	}{
		{name: "таймаут", delay: 200 * time.Millisecond, want: ErrTimeout, retries: 1, calls: 2},
		{name: "5xx с повтором", status: 503, want: ErrUnavailable, retries: 1, calls: 2},
		{name: "429", status: 429, want: ErrRateLimit, retries: 0, calls: 1},
		{name: "401 без повтора", status: 401, want: ErrConfig, retries: 2, calls: 1},
		{name: "пустой текст", status: 200, body: `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`, want: ErrEmpty, calls: 1},
		{name: "content null", status: 200, body: `{"choices":[{"message":{"content":null},"finish_reason":"content_filter"}]}`, want: ErrEmpty, calls: 1},
		{name: "нет choices", status: 200, body: `{"choices":[]}`, want: ErrBadResponse, calls: 1},
		{name: "не JSON", status: 200, body: `<html>oops</html>`, want: ErrBadResponse, calls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tt.delay > 0 {
					select {
					case <-time.After(tt.delay):
					case <-r.Context().Done():
					}
					return
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			// Act
			_, err := newTestClient(t, srv.URL, 50*time.Millisecond, tt.retries).Complete(context.Background(), req)

			// Assert
			var llmErr *Error
			if !errors.As(err, &llmErr) || llmErr.Kind != tt.want {
				t.Fatalf("err = %v, want kind %s", err, tt.want)
			}
			if calls.Load() != tt.calls {
				t.Errorf("запросов: %d, ожидалось %d", calls.Load(), tt.calls)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Error("текст ошибки содержит ключ API")
			}
		})
	}
}

func TestCompleteUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // порт закрыт — соединение будет отклонено

	_, err := newTestClient(t, url, time.Second, 0).Complete(context.Background(), req)

	var llmErr *Error
	if !errors.As(err, &llmErr) || llmErr.Kind != ErrUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestRateLimitRetryWaitsRetryAfter(t *testing.T) {
	// Arrange
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, time.Second, 1)
	var slept []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }

	// Act
	resp, err := c.Complete(context.Background(), req)

	// Assert
	if err != nil || resp.Text != "ok" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if len(slept) != 1 || slept[0] != 7*time.Second {
		t.Errorf("паузы = %v, ожидалась одна пауза 7s", slept)
	}
}

func TestRetryDelay(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		attempt int
		want    time.Duration
	}{
		{"5xx — секунда", &Error{Kind: ErrUnavailable}, 1, time.Second},
		{"429 без Retry-After — 3 с", &Error{Kind: ErrRateLimit}, 1, 3 * time.Second},
		{"429 второй повтор — 6 с", &Error{Kind: ErrRateLimit}, 2, 6 * time.Second},
		{"Retry-After ограничен 15 с", &Error{Kind: ErrRateLimit, RetryAfter: time.Minute}, 1, 15 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryDelay(tt.err, tt.attempt); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompleteWithToolCalling(t *testing.T) {
	// Arrange: модель отвечает вызовом инструмента без текста (content: null).
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Казань\"}"}}]},
			"finish_reason":"tool_calls"}]}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, time.Second, 0)
	params := json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`)

	// Act: история с предыдущим вызовом и его результатом.
	resp, err := c.Complete(context.Background(), Request{
		Messages: []domain.Message{
			{Role: domain.RoleUser, Content: "погода?"},
			{Role: domain.RoleAssistant, ToolCalls: []domain.ToolCall{{ID: "c0", Name: "get_schedule", Arguments: `{}`}}},
			{Role: domain.RoleTool, ToolCallID: "c0", Content: `{"data":1}`},
		},
		Tools: []Tool{{Name: "get_weather", Description: "погода", Parameters: params}},
	})

	// Assert: вызов взят из структурированного поля, а не из текста.
	if err != nil || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "get_weather" ||
		resp.ToolCalls[0].Arguments != `{"city":"Казань"}` || resp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	tools := got["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if got["tool_choice"] != "auto" || fn["name"] != "get_weather" || fn["parameters"].(map[string]any)["required"] == nil {
		t.Errorf("tools в запросе: %v", got["tools"])
	}
	msgs := got["messages"].([]any)
	asst := msgs[1].(map[string]any)
	tool := msgs[2].(map[string]any)
	if asst["content"] != nil || asst["tool_calls"] == nil || tool["role"] != "tool" || tool["tool_call_id"] != "c0" {
		t.Errorf("сообщения: %v", msgs)
	}
}
