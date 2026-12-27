// Package mcpclient — MCP-клиент внутри бота (хоста).
//
// Отвечает за: запуск и подключение к MCP-серверу, обнаружение инструментов
// (tools/list), проверку аргументов по inputSchema до вызова, проверку
// результата по outputSchema после вызова и понятные ошибки при сбоях.
// Схемы инструментов бот получает только отсюда — в коде обработчиков их нет.
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ToolInfo — то, что бот знает об инструменте после обнаружения.
type ToolInfo struct {
	Name        string
	Title       string
	Description string
	ReadOnly    bool            // annotations.readOnlyHint
	InputSchema json.RawMessage // JSON Schema аргументов — передаётся модели как есть
}

// Error — ошибка уровня клиента. Code — машинный код для бота и аудита.
type Error struct {
	Code string // unavailable | unknown_tool | invalid_arguments | bad_result | <код сервера>
	Msg  string
}

func (e *Error) Error() string { return "mcp: " + e.Code + ": " + e.Msg }

// Коды ошибок клиента. Ошибки инструмента приходят с кодом сервера
// (city_not_found, weather_timeout, untrusted_context, ...).
const (
	CodeUnavailable = "unavailable"
	CodeUnknownTool = "unknown_tool"
	CodeInvalidArgs = "invalid_arguments"
	CodeBadResult   = "bad_result"
)

// Dialer создаёт новый транспорт к серверу (новый процесс или соединение в памяти).
type Dialer func() (mcp.Transport, error)

// CommandDialer запускает сервер дочерним процессом с заданным окружением.
// Процесс получает только переданные переменные (плюс PATH и HOME), а не всё
// окружение бота: токен Telegram и ключ LLM серверу не нужны.
func CommandDialer(command string, env map[string]string, stderr io.Writer) Dialer {
	return func() (mcp.Transport, error) {
		fields := strings.Fields(command)
		if len(fields) == 0 {
			return nil, errors.New("MCP_SERVER_COMMAND пуст")
		}
		cmd := exec.Command(fields[0], fields[1:]...)
		// -env-file "" — сервер не читает .env сам: всё нужное передано здесь.
		cmd.Args = append(cmd.Args, "-env-file", "")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Stderr = stderr
		return &mcp.CommandTransport{Command: cmd, TerminateDuration: 2 * time.Second}, nil
	}
}

type tool struct {
	info ToolInfo
	in   *jsonschema.Resolved
	out  *jsonschema.Resolved // nil — сервер не объявил outputSchema
}

// Client — потокобезопасный MCP-клиент с переподключением.
type Client struct {
	dial        Dialer
	log         *slog.Logger
	callTimeout time.Duration
	retryEvery  time.Duration // не чаще одной попытки переподключения за этот период

	mu          sync.Mutex
	session     *mcp.ClientSession
	tools       map[string]tool
	changed     *atomic.Bool
	lastAttempt time.Time
	lastErr     error
}

// New создаёт клиента. Подключение — в Connect (или лениво при первом вызове).
func New(dial Dialer, log *slog.Logger) *Client {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Client{dial: dial, log: log, callTimeout: 20 * time.Second, retryEvery: 10 * time.Second}
}

// Connect подключается к серверу и получает список инструментов.
// Ошибка не фатальна для бота: он продолжит работать без инструментов.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectLocked(ctx)
}

func (c *Client) connectLocked(ctx context.Context) error {
	c.lastAttempt = time.Now()
	t, err := c.dial()
	if err != nil {
		return c.fail(err)
	}
	changed := new(atomic.Bool)
	client := mcp.NewClient(&mcp.Implementation{Name: "itmo-tg-ai-bot", Version: "2.0.0"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed.Store(true) },
	})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Connect выполняет initialize: согласование версии протокола и возможностей.
	session, err := client.Connect(ctx, t, nil)
	if err != nil {
		return c.fail(fmt.Errorf("инициализация: %w", err))
	}
	if session.InitializeResult().Capabilities.Tools == nil {
		_ = session.Close()
		return c.fail(errors.New("сервер не объявил возможность tools"))
	}
	tools, err := c.discover(ctx, session)
	if err != nil {
		_ = session.Close()
		return c.fail(err)
	}
	c.session, c.tools, c.lastErr, c.changed = session, tools, nil, changed
	c.log.Info("mcp: подключено", "server", session.InitializeResult().ServerInfo.Name,
		"protocol", session.InitializeResult().ProtocolVersion, "tools", len(tools))
	return nil
}

func (c *Client) discover(ctx context.Context, session *mcp.ClientSession) (map[string]tool, error) {
	tools := map[string]tool{}
	for t, err := range session.Tools(ctx, nil) { // все страницы tools/list
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		parsed, err := parseTool(t)
		if err != nil {
			// Инструмент с некорректной схемой не допускается к модели.
			c.log.Warn("mcp: инструмент пропущен", "code", "invalid_schema")
			continue
		}
		tools[t.Name] = parsed
	}
	return tools, nil
}

func (c *Client) fail(err error) error {
	c.session, c.tools, c.lastErr = nil, nil, err
	c.log.Warn("mcp: сервер недоступен", "error", err)
	return &Error{Code: CodeUnavailable, Msg: err.Error()}
}

func parseTool(t *mcp.Tool) (tool, error) {
	in, err := resolve(t.InputSchema)
	if err != nil || in == nil {
		return tool{}, fmt.Errorf("inputSchema: %v", err)
	}
	var out *jsonschema.Resolved
	if t.OutputSchema != nil {
		if out, err = resolve(t.OutputSchema); err != nil {
			return tool{}, fmt.Errorf("outputSchema: %v", err)
		}
	}
	raw, _ := json.Marshal(t.InputSchema)
	readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
	return tool{info: ToolInfo{Name: t.Name, Title: t.Title, Description: t.Description,
		ReadOnly: readOnly, InputSchema: raw}, in: in, out: out}, nil
}

// resolve превращает схему из tools/list (map[string]any) в проверяемую.
func resolve(schema any) (*jsonschema.Resolved, error) {
	if schema == nil {
		return nil, nil
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return s.Resolve(nil)
}

// ensure возвращает живую сессию, при необходимости переподключаясь
// (не чаще retryEvery, чтобы не запускать процесс на каждое сообщение).
func (c *Client) ensure(ctx context.Context) (*mcp.ClientSession, map[string]tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		if c.changed.Swap(false) {
			refresh, cancel := context.WithTimeout(ctx, c.callTimeout)
			defer cancel()
			tools, err := c.discover(refresh, c.session)
			if err != nil {
				_ = c.session.Close()
				c.lastAttempt = time.Now()
				return nil, nil, c.fail(err)
			}
			c.tools = tools
		}
		return c.session, c.tools, nil
	}
	if time.Since(c.lastAttempt) < c.retryEvery && c.lastErr != nil {
		return nil, nil, &Error{Code: CodeUnavailable, Msg: c.lastErr.Error()}
	}
	if err := c.connectLocked(ctx); err != nil {
		return nil, nil, err
	}
	return c.session, c.tools, nil
}

// drop закрывает сломанную сессию; следующее обращение переподключится.
func (c *Client) drop(s *mcp.ClientSession, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == s {
		_ = s.Close()
		c.session, c.tools, c.lastErr, c.lastAttempt = nil, nil, err, time.Time{}
		c.log.Warn("mcp: соединение потеряно", "error", err)
	}
}

// Tools — обнаруженные инструменты, отсортированные по имени.
func (c *Client) Tools(ctx context.Context) ([]ToolInfo, error) {
	_, tools, err := c.ensure(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ToolInfo, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Validate проверяет аргументы по inputSchema инструмента без вызова.
// Используется и перед подготовкой действия, требующего подтверждения.
func (c *Client) Validate(ctx context.Context, name string, args json.RawMessage) error {
	_, tools, err := c.ensure(ctx)
	if err != nil {
		return err
	}
	_, err = checkArgs(tools, name, args)
	return err
}

func checkArgs(tools map[string]tool, name string, args json.RawMessage) (tool, error) {
	t, ok := tools[name]
	if !ok {
		// Разрешены только инструменты, обнаруженные у настроенного сервера.
		return tool{}, &Error{Code: CodeUnknownTool, Msg: fmt.Sprintf("инструмент %q не предоставлен сервером", name)}
	}
	var v any
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return tool{}, &Error{Code: CodeInvalidArgs, Msg: "аргументы не являются JSON-объектом"}
	}
	if err := t.in.Validate(v); err != nil {
		return tool{}, &Error{Code: CodeInvalidArgs, Msg: err.Error()}
	}
	return t, nil
}

// Call проверяет аргументы, вызывает инструмент и проверяет результат.
// meta — доверенный контекст приложения (_meta), модель его не формирует.
// Возвращает structuredContent как JSON.
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage, meta map[string]any) (json.RawMessage, error) {
	return c.call(ctx, name, args, meta, nil)
}

// CallChecked also requires the operation kind expected by the application's access policy.
func (c *Client) CallChecked(ctx context.Context, name string, args json.RawMessage, meta map[string]any, readOnly bool) (json.RawMessage, error) {
	return c.call(ctx, name, args, meta, &readOnly)
}

func (c *Client) call(ctx context.Context, name string, args json.RawMessage, meta map[string]any, readOnly *bool) (json.RawMessage, error) {
	session, tools, err := c.ensure(ctx)
	if err != nil {
		return nil, err
	}
	t, err := checkArgs(tools, name, args)
	if err != nil {
		return nil, err
	}
	if readOnly != nil && t.info.ReadOnly != *readOnly {
		return nil, &Error{Code: "forbidden_tool", Msg: "тип операции не соответствует политике"}
	}
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args, Meta: meta})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &Error{Code: CodeUnavailable, Msg: "сервер не ответил вовремя"}
		}
		// Ошибка протокола или разрыв (процесс упал) — переподключимся в следующий раз.
		c.drop(session, err)
		return nil, &Error{Code: CodeUnavailable, Msg: err.Error()}
	}
	if res.IsError {
		code, msg := splitToolError(res)
		return nil, &Error{Code: code, Msg: msg}
	}
	if res.StructuredContent == nil {
		return nil, &Error{Code: CodeBadResult, Msg: "нет structuredContent"}
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return nil, &Error{Code: CodeBadResult, Msg: err.Error()}
	}
	if t.out != nil {
		var v any
		_ = json.Unmarshal(raw, &v)
		if err := t.out.Validate(v); err != nil {
			return nil, &Error{Code: CodeBadResult, Msg: "результат не соответствует outputSchema: " + err.Error()}
		}
	}
	return raw, nil
}

// splitToolError разбирает текст ошибки инструмента «код: сообщение».
func splitToolError(res *mcp.CallToolResult) (string, string) {
	text := ""
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			text = tc.Text
			break
		}
	}
	code, msg, ok := strings.Cut(text, ": ")
	if !ok || code == "" || strings.ContainsAny(code, " \"") {
		// Ошибка проверки схемы на стороне SDK: "validating arguments: ..." и т. п.
		return CodeInvalidArgs, text
	}
	return code, msg
}

// Close завершает сессию (и дочерний процесс).
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return nil
	}
	err := c.session.Close()
	c.session = nil
	return err
}
