package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/mcpserver"
)

const schedule = `{"timezone":"Europe/Moscow","lessons":[
 {"date":"2026-10-12","start":"09:50","end":"11:20","title":"Базы данных","location":"ауд. 1410"}]}`

// memDialer — каждый вызов поднимает новый сервер в памяти (как новый процесс).
func memDialer(t *testing.T, build func() *mcp.Server) (Dialer, *int) {
	dials := 0
	return func() (mcp.Transport, error) {
		dials++
		st, ct := mcp.NewInMemoryTransports()
		if _, err := build().Connect(context.Background(), st, nil); err != nil {
			t.Fatal(err)
		}
		return ct, nil
	}, &dials
}

func labServer(t *testing.T) func() *mcp.Server {
	return func() *mcp.Server {
		s, _ := mcpserver.ParseSchedule([]byte(schedule))
		srv, err := mcpserver.New(mcpserver.Deps{Weather: &mcpserver.WeatherClient{}, Schedule: s})
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
}

func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestDiscoveryAndCall(t *testing.T) {
	// Arrange
	dial, _ := memDialer(t, labServer(t))
	c := New(dial, nil)

	// Act
	tools, err := c.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.Call(context.Background(), "get_schedule", json.RawMessage(`{"date":"2026-10-12"}`), nil)

	// Assert: инструменты и пометки пришли от сервера, результат прошёл outputSchema.
	if len(tools) != 3 || tools[0].Name != "add_reminder" || tools[0].ReadOnly || !tools[1].ReadOnly {
		t.Fatalf("tools: %+v", tools)
	}
	if err != nil {
		t.Fatal(err)
	}
	var out mcpserver.ScheduleOut
	_ = json.Unmarshal(raw, &out)
	if len(out.Lessons) != 1 || out.Lessons[0].Title != "Базы данных" {
		t.Fatalf("результат: %s", raw)
	}
}

func TestUnknownToolRejectedWithoutServerCall(t *testing.T) {
	dial, _ := memDialer(t, labServer(t))
	c := New(dial, nil)

	_, err := c.Call(context.Background(), "run_shell", json.RawMessage(`{"cmd":"rm -rf /"}`), nil)

	if codeOf(err) != CodeUnknownTool {
		t.Fatalf("ожидалась unknown_tool, получено %v", err)
	}
}

func TestExtraArgumentsRejected(t *testing.T) {
	dial, _ := memDialer(t, labServer(t))
	c := New(dial, nil)
	cases := map[string]string{
		"лишнее поле":        `{"date":"2026-10-12","path":"/etc/passwd"}`,
		"нет обязательного":  `{}`,
		"не тот тип":         `{"date": 20261012}`,
		"не объект":          `["2026-10-12"]`,
		"не JSON":            `{date:`,
		"owner в add_remind": `{"text":"x","remind_at":"2026-10-13T18:30:00+03:00","owner":1}`,
	}
	for name, args := range cases {
		tool := "get_schedule"
		if name == "owner в add_remind" {
			tool = "add_reminder"
		}
		if err := c.Validate(context.Background(), tool, json.RawMessage(args)); codeOf(err) != CodeInvalidArgs {
			t.Errorf("%s: ожидалась invalid_arguments, получено %v", name, err)
		}
	}
}

func TestToolErrorCodeIsPreserved(t *testing.T) {
	dial, _ := memDialer(t, labServer(t))
	c := New(dial, nil)

	// add_reminder без доверенного контекста: сервер отказывает с кодом.
	_, err := c.Call(context.Background(), "add_reminder",
		json.RawMessage(`{"text":"x","remind_at":"2030-01-01T10:00:00+03:00"}`), nil)

	if codeOf(err) != "untrusted_context" {
		t.Fatalf("код ошибки: %v", err)
	}
}

func TestBadResultStructureRejected(t *testing.T) {
	// Сервер объявляет outputSchema, но возвращает другую структуру.
	build := func() *mcp.Server {
		srv := mcp.NewServer(&mcp.Implementation{Name: "broken", Version: "1"}, nil)
		out := &jsonschema.Schema{Type: "object", Required: []string{"date"},
			Properties: map[string]*jsonschema.Schema{"date": {Type: "string"}}}
		srv.AddTool(&mcp.Tool{Name: "get_schedule", InputSchema: &jsonschema.Schema{Type: "object"}, OutputSchema: out},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{StructuredContent: map[string]any{"oops": 1},
					Content: []mcp.Content{&mcp.TextContent{Text: "{}"}}}, nil
			})
		return srv
	}
	dial, _ := memDialer(t, build)
	c := New(dial, nil)

	_, err := c.Call(context.Background(), "get_schedule", json.RawMessage(`{}`), nil)

	if codeOf(err) != CodeBadResult {
		t.Fatalf("ожидалась bad_result, получено %v", err)
	}
}

func TestServerUnavailableAndReconnect(t *testing.T) {
	// Arrange: первый запуск сервера падает, второй успешен.
	failing := true
	good, dials := memDialer(t, labServer(t))
	dial := func() (mcp.Transport, error) {
		if failing {
			return nil, errors.New("exec: bin/mcp-server: no such file")
		}
		return good()
	}
	c := New(dial, nil)
	c.retryEvery = 0

	// Act + Assert: недоступен — понятная ошибка, бот не падает.
	if err := c.Connect(context.Background()); codeOf(err) != CodeUnavailable {
		t.Fatalf("ожидалась unavailable: %v", err)
	}
	if _, err := c.Tools(context.Background()); codeOf(err) != CodeUnavailable {
		t.Fatalf("Tools при недоступном сервере: %v", err)
	}
	failing = false
	if tools, err := c.Tools(context.Background()); err != nil || len(tools) != 3 || *dials != 1 {
		t.Fatalf("после восстановления: %v %d", err, *dials)
	}
}

func TestReconnectIsRateLimited(t *testing.T) {
	attempts := 0
	c := New(func() (mcp.Transport, error) { attempts++; return nil, errors.New("down") }, nil)
	c.retryEvery = time.Hour

	_ = c.Connect(context.Background())
	for range 5 {
		_, _ = c.Tools(context.Background())
	}

	if attempts != 1 {
		t.Fatalf("попыток запуска сервера: %d, want 1", attempts)
	}
}

func TestDiscoveryRefreshesAfterListChanged(t *testing.T) {
	srv := labServer(t)()
	dial, _ := memDialer(t, func() *mcp.Server { return srv })
	client := New(dial, nil)
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "new_read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
			return nil, struct{}{}, nil
		})
	// The SDK batches list_changed notifications before delivering them to the client.
	ctx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		tools, err := client.Tools(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) == 4 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("список инструментов не обновился")
		case <-tick.C:
		}
	}
	_, err := client.CallChecked(ctx, "new_read", json.RawMessage(`{}`), nil, false)
	if codeOf(err) != "forbidden_tool" {
		t.Fatalf("признак чтения не проверен: %v", err)
	}
}
