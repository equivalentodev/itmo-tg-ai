package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/assistant"
	. "itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/mcpclient"
)

// fakeTools — MCP-клиент без сервера: фиксированный список и запись вызовов.
type fakeTools struct {
	down  bool
	calls []string
}

func (f *fakeTools) Tools(context.Context) ([]mcpclient.ToolInfo, error) {
	if f.down {
		return nil, &mcpclient.Error{Code: mcpclient.CodeUnavailable}
	}
	schema := json.RawMessage(`{"type":"object"}`)
	return []mcpclient.ToolInfo{
		{Name: "add_reminder", Title: "Создать напоминание", InputSchema: schema},
		{Name: "get_schedule", Title: "Расписание занятий", ReadOnly: true, InputSchema: schema},
		{Name: "get_weather", Title: "Текущая погода", ReadOnly: true, InputSchema: schema},
	}, nil
}

func (f *fakeTools) Validate(context.Context, string, json.RawMessage) error { return nil }

func (f *fakeTools) Call(_ context.Context, name string, _ json.RawMessage, _ map[string]any) (json.RawMessage, error) {
	f.calls = append(f.calls, name)
	if name == "add_reminder" {
		return json.RawMessage(`{"reminder_id":7,"text":"отчёт","remind_at":"2026-10-13T18:30:00+03:00","timezone":"Europe/Moscow","created":true}`), nil
	}
	return nil, errors.New("unexpected")
}

var hNow = time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)

func newAgentFixture(t *testing.T, tools *fakeTools) (fixture, *AgentMem) {
	t.Helper()
	store, fake, out := NewMemStore(), &FakeLLM{}, &fakeSender{}
	mem := NewAgentMem(func() time.Time { return hNow })
	svc := assistant.NewService(store, fake, assistant.Limits{MaxMessages: 20, MaxChars: 100_000}, nil)
	if err := svc.EnableAgent(assistant.AgentOptions{Store: mem, Tools: tools, TrustSecret: "s",
		DefaultZone: "Europe/Moscow", Now: func() time.Time { return hNow }}); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(svc, out, slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second)
	return fixture{h: h, store: store, llm: fake, out: out}, mem
}

func callback(from int64, data string) *models.Update {
	return &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "cb", From: models.User{ID: from}, Data: data,
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{
			Chat: models.Chat{ID: from, Type: models.ChatTypePrivate}}},
	}}
}

func TestToolsCommandListsToolsFromMCP(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeTools{})

	f.h.Handle(context.Background(), private("/tools"))

	assertTexts(t, f.out.texts(), "Доступные инструменты:\n"+
		"• add_reminder — создать напоминание (изменение, нужно подтверждение)\n"+
		"• get_schedule — расписание занятий (чтение)\n"+
		"• get_weather — текущая погода (чтение)\n\n"+
		"Просто напишите запрос: «погода в Казани», «пары завтра», «напомни в пятницу в 10:00 сдать лабу».")
}

func TestToolsCommandWhenServerIsDown(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeTools{down: true})

	f.h.Handle(context.Background(), private("/tools"))

	assertTexts(t, f.out.texts(), textToolsUnavailable)
}

func TestTimezoneCommand(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeTools{})

	f.h.Handle(context.Background(), private("/timezone"))
	f.h.Handle(context.Background(), private("/timezone Mars/Base"))
	f.h.Handle(context.Background(), private("/timezone Asia/Yekaterinburg"))
	f.h.Handle(context.Background(), private("/timezone"))

	assertTexts(t, f.out.texts(),
		"Часовой пояс не задан. Задайте его, чтобы создавать напоминания: /timezone Europe/Moscow",
		textBadTimezone,
		"Часовой пояс сохранён: Asia/Yekaterinburg\nСейчас там: 12.10.2026 14:00 (UTC+05:00)\nЕсли время неверное, укажите другую зону.",
		"Часовой пояс: Asia/Yekaterinburg\nСейчас там: 12.10.2026 14:00 (UTC+05:00)")
}

func TestWhyShowsLastDecisionWithoutSecrets(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeTools{})
	f.h.Handle(context.Background(), private("/why"))
	f.h.Handle(context.Background(), private("/timezone Europe/Moscow"))
	f.llm.Reply = Script(ToolCall("ask_clarification", `{"question":"Во сколько напомнить?"}`))
	f.h.Handle(context.Background(), private("Напомни вечером про лабу"))

	f.h.Handle(context.Background(), private("/why"))

	got := f.out.texts()
	if got[0] != textNoDecisions {
		t.Errorf("без запросов: %q", got[0])
	}
	want := "Последний запрос: 12.10.2026 12:00 (Europe/Moscow)\nДействие: уточнение у пользователя\n" +
		"Проверка: —\nВыполнение: уточнение у пользователя\nПричина: не хватает данных: Во сколько напомнить?\nДлительность: 0 мс"
	if last := got[len(got)-1]; last != want {
		t.Errorf("/why:\n%s", last)
	}
	// Ни системной инструкции, ни ID пользователя в ответе.
	if last := got[len(got)-1]; strings.Contains(last, "Инструменты") || strings.Contains(last, "42") {
		t.Error("/why раскрывает лишнее")
	}
}

func TestReminderConfirmationFlow(t *testing.T) {
	tools := &fakeTools{}
	f, mem := newAgentFixture(t, tools)
	f.h.Handle(context.Background(), private("/timezone Europe/Moscow"))
	f.llm.Reply = Script(ToolCall("add_reminder", `{"text":"отчёт","remind_at":"2026-10-13T18:30:00+03:00"}`))

	f.h.Handle(context.Background(), private("Напомни завтра в 18:30 отчёт"))

	msg := f.out.messages[len(f.out.messages)-1]
	id := mem.Pending(chatID)[0].ID
	if len(msg.Buttons) != 1 || msg.Buttons[0][0].Data != "rem:ok:"+id || msg.Buttons[0][1].Data != "rem:no:"+id {
		t.Fatalf("кнопки: %+v", msg.Buttons)
	}
	if len(tools.calls) != 0 {
		t.Fatal("add_reminder вызван до подтверждения")
	}

	// Чужой пользователь нажимает кнопку (подделанный callback) — ничего не происходит.
	f.h.Handle(context.Background(), callback(999, "rem:ok:"+id))
	if len(tools.calls) != 0 {
		t.Fatal("чужое подтверждение выполнено")
	}

	// Владелец подтверждает, затем нажимает ещё раз.
	f.h.Handle(context.Background(), callback(chatID, "rem:ok:"+id))
	f.h.Handle(context.Background(), callback(chatID, "rem:ok:"+id))

	got := f.out.texts()
	if len(tools.calls) != 1 {
		t.Fatalf("вызовов add_reminder: %d", len(tools.calls))
	}
	assertTexts(t, got[len(got)-2:],
		"Напоминание создано: №7\nотчёт\n13.10.2026 18:30 (Europe/Moscow, UTC+03:00)\nОтправка напоминаний появится в следующей версии бота.",
		"Это напоминание уже создано (№7). Повторно не создаю.")
}

func TestReminderCancelButton(t *testing.T) {
	tools := &fakeTools{}
	f, mem := newAgentFixture(t, tools)
	f.h.Handle(context.Background(), private("/timezone Europe/Moscow"))
	f.llm.Reply = Script(ToolCall("add_reminder", `{"text":"отчёт","remind_at":"2026-10-13T18:30:00+03:00"}`))
	f.h.Handle(context.Background(), private("Напомни завтра в 18:30 отчёт"))
	id := mem.Pending(chatID)[0].ID

	f.h.Handle(context.Background(), callback(chatID, "rem:no:"+id))
	f.h.Handle(context.Background(), callback(chatID, "rem:ok:"+id))

	got := f.out.texts()
	assertTexts(t, got[len(got)-2:], textReminderCancelled, "Это напоминание уже отменено.")
	if len(tools.calls) != 0 {
		t.Fatal("после отмены вызван add_reminder")
	}
}
