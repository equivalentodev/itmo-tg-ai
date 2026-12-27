package telegram

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/assistant"
	. "itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/llm"
)

const chatID int64 = 42

type sent struct {
	ChatID   int64
	Text     string
	Buttons  [][]Button
	Entities []Entity
}

type fakeSender struct {
	mu        sync.Mutex
	messages  []sent
	callbacks []string
	// rejectFormatted имитирует отказ Telegram принять entities (HTTP 400).
	rejectFormatted bool
}

func (f *fakeSender) SendText(_ context.Context, chatID int64, text string, buttons [][]Button) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, sent{ChatID: chatID, Text: text, Buttons: buttons})
	return nil
}

func (f *fakeSender) SendFormatted(_ context.Context, chatID int64, text string, entities []Entity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rejectFormatted {
		return errors.New("Bad Request: can't parse entities")
	}
	f.messages = append(f.messages, sent{ChatID: chatID, Text: text, Entities: entities})
	return nil
}

func (f *fakeSender) SendTyping(context.Context, int64) error { return nil }

func (f *fakeSender) AnswerCallback(_ context.Context, _ string, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callbacks = append(f.callbacks, text)
	return nil
}

func (f *fakeSender) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.messages {
		out = append(out, m.Text)
	}
	return out
}

type fixture struct {
	h     *Handler
	store *MemStore
	llm   *FakeLLM
	out   *fakeSender
}

func newFixture() fixture {
	store, fake, out := NewMemStore(), &FakeLLM{}, &fakeSender{}
	svc := assistant.NewService(store, fake, assistant.Limits{MaxMessages: 20, MaxChars: 100_000}, nil)
	h := NewHandler(svc, out, slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second)
	return fixture{h: h, store: store, llm: fake, out: out}
}

func private(text string) *models.Update {
	return &models.Update{Message: &models.Message{
		Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate},
		From: &models.User{ID: chatID},
		Text: text,
	}}
}

func assertTexts(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("отправлено:\n%q\nожидалось:\n%q", got, want)
	}
}

func TestPlainTextGoesToModelAndReplyIsSent(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("Что такое горутина?"))

	assertTexts(t, f.out.texts(), "ответ модели")
	if f.llm.Calls() != 1 {
		t.Errorf("вызовов модели: %d", f.llm.Calls())
	}
}

func TestModeCommandSwitchesModeWithoutCallingModel(t *testing.T) {
	f := newFixture()
	f.store.Seed(chatID, User("q"), Assistant("a"))

	f.h.Handle(context.Background(), private("/translate"))

	assertTexts(t, f.out.texts(),
		"Режим «Перевод»: напишите язык и текст, например «на английский: Привет!».\nИстория предыдущего режима очищена.")
	if f.llm.Calls() != 0 {
		t.Error("команда не должна отправляться модели")
	}
	if len(f.store.History(chatID)) != 0 {
		t.Error("история не очищена")
	}
}

// Сценарий 6: /settings показывает настройки и принимает только разрешённые значения.
func TestSettingsShowsCurrentValuesWithButtons(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("/settings"))

	assertTexts(t, f.out.texts(), "Текущие настройки:\nРежим: Учёба (/study)\nМодель: test-model\n"+
		"Temperature: 0.7\n\nВыберите temperature кнопкой ниже или командой /settings 0.3.")
	wantButtons := [][]Button{{{"0.0", "temp:0.0"}, {"0.3", "temp:0.3"}, {"0.7", "temp:0.7"}, {"1.0", "temp:1.0"}}}
	if got := f.out.messages[0].Buttons; !reflect.DeepEqual(got, wantButtons) {
		t.Errorf("кнопки = %v", got)
	}
}

func TestSettingsAcceptsAllowedTemperature(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("/settings 0.3"))
	f.h.Handle(context.Background(), private("Привет"))

	assertTexts(t, f.out.texts(), "Temperature: 0.3. Применится со следующего запроса.", "ответ модели")
	if got := f.llm.Last().Temperature; got != 0.3 {
		t.Errorf("в запрос передана temperature %v", got)
	}
}

func TestSettingsRejectsInvalidTemperatureBeforeAPI(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("/settings 1.5"))

	assertTexts(t, f.out.texts(), "Недопустимое значение temperature. Выберите 0.0, 0.3, 0.7 или 1.0.")
	st, _ := f.store.GetSettings(context.Background(), chatID)
	if st.Temperature != 0.7 {
		t.Errorf("temperature изменилась: %v", st.Temperature)
	}
	if f.llm.Calls() != 0 {
		t.Error("модель не должна вызываться")
	}
}

func TestTemperatureButtonSavesValue(t *testing.T) {
	f := newFixture()
	upd := &models.Update{CallbackQuery: &models.CallbackQuery{
		ID:   "cb",
		From: models.User{ID: chatID},
		Data: "temp:1.0",
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{
			Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate},
		}},
	}}

	f.h.Handle(context.Background(), upd)

	assertTexts(t, f.out.texts(), "Temperature: 1.0. Применится со следующего запроса.")
	st, _ := f.store.GetSettings(context.Background(), chatID)
	if st.Temperature != 1.0 {
		t.Errorf("temperature = %v", st.Temperature)
	}
}

func TestTemperatureButtonWithForgedValueIsRejected(t *testing.T) {
	f := newFixture()
	upd := &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "cb", From: models.User{ID: chatID}, Data: "temp:9.9",
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{
			Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate},
		}},
	}}

	f.h.Handle(context.Background(), upd)

	if !reflect.DeepEqual(f.out.callbacks, []string{textBadTemperature}) || len(f.out.messages) != 0 {
		t.Errorf("callbacks=%q messages=%q", f.out.callbacks, f.out.texts())
	}
}

func TestResetConfirmsAndKeepsSettings(t *testing.T) {
	f := newFixture()
	f.h.Handle(context.Background(), private("/review"))
	f.store.Seed(chatID, User("q"), Assistant("a"))

	f.h.Handle(context.Background(), private("/reset"))

	got := f.out.texts()
	assertTexts(t, got[1:], "История диалога очищена. Режим «Ревью кода» и temperature 0.7 сохранены.")
	if len(f.store.History(chatID)) != 0 {
		t.Error("история не очищена")
	}
}

// Сценарий 7: ошибка LLM превращается в короткое безопасное сообщение.
func TestLLMErrorsBecomeSafeMessages(t *testing.T) {
	tests := []struct {
		kind llm.ErrorKind
		want string
	}{
		{llm.ErrTimeout, "Модель не ответила вовремя. Попробуйте ещё раз чуть позже."},
		{llm.ErrUnavailable, "Сервис языковой модели сейчас недоступен. Попробуйте позже."},
		{llm.ErrRateLimit, "Слишком много запросов к модели. Подождите минуту и повторите."},
		{llm.ErrConfig, "Не удалось обратиться к модели из-за ошибки настройки. Сообщите администратору бота."},
		{llm.ErrEmpty, "Модель вернула пустой или некорректный ответ. Попробуйте переформулировать запрос."},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind), func(t *testing.T) {
			f := newFixture()
			f.llm.Reply = func(llm.Request) (llm.Response, error) {
				return llm.Response{}, &llm.Error{Kind: tt.kind, Status: 500}
			}

			f.h.Handle(context.Background(), private("вопрос"))

			assertTexts(t, f.out.texts(), tt.want)
			if len(f.store.History(chatID)) != 0 {
				t.Error("при ошибке история не сохраняется")
			}
		})
	}
}

// Сценарий 8: длинный ответ отправляется частями без потери текста.
func TestLongReplyIsSplitIntoOrderedParts(t *testing.T) {
	f := newFixture()
	var b strings.Builder
	for i := 0; b.Len() < 20_000; i++ {
		b.WriteString("Строка номер ")
		b.WriteString(strings.Repeat("я", i%50))
		b.WriteString(" 🙂\n")
	}
	long := strings.TrimSpace(b.String())
	f.llm.Reply = func(llm.Request) (llm.Response, error) { return llm.Response{Text: long}, nil }

	f.h.Handle(context.Background(), private("дай длинный ответ"))

	parts := f.out.texts()
	if len(parts) < 3 {
		t.Fatalf("частей: %d", len(parts))
	}
	for i, p := range parts {
		if n := len(utf16.Encode([]rune(p))); n > MaxMessageLen || strings.TrimSpace(p) == "" {
			t.Errorf("часть %d: длина %d", i, n)
		}
	}
	// Части режутся по переводу строки, а сам перевод на границе Telegram всё равно
	// обрезал бы — поэтому склеиваем через "\n".
	if strings.Join(parts, "\n") != long {
		t.Error("склейка частей не совпадает с исходным ответом")
	}
}

func TestCodeBlockInReplyIsSentAsPreEntity(t *testing.T) {
	// Arrange
	f := newFixture()
	f.llm.Reply = func(llm.Request) (llm.Response, error) {
		return llm.Response{Text: "Пример:\n```python\nprint(1)\n```\nФункция `print` выводит текст."}, nil
	}

	// Act
	f.h.Handle(context.Background(), private("покажи пример"))

	// Assert
	want := []sent{{
		ChatID: chatID,
		Text:   "Пример:\nprint(1)\nФункция print выводит текст.",
		Entities: []Entity{
			{Type: "pre", Offset: 8, Length: 8, Language: "python"},
			{Type: "code", Offset: 25, Length: 5},
		},
	}}
	if !reflect.DeepEqual(f.out.messages, want) {
		t.Errorf("отправлено %+v\nожидалось %+v", f.out.messages, want)
	}
}

func TestRejectedFormattingFallsBackToPlainText(t *testing.T) {
	f := newFixture()
	f.out.rejectFormatted = true
	f.llm.Reply = func(llm.Request) (llm.Response, error) {
		return llm.Response{Text: "```go\nfmt.Println(1)\n```"}, nil
	}

	f.h.Handle(context.Background(), private("покажи пример"))

	// Разметка не принята — пользователь всё равно получает код, но без оформления.
	assertTexts(t, f.out.texts(), "fmt.Println(1)")
}

func TestTruncatedReplyGetsNotice(t *testing.T) {
	f := newFixture()
	f.llm.Reply = func(llm.Request) (llm.Response, error) {
		return llm.Response{Text: "Начало ответа", Truncated: true}, nil
	}

	f.h.Handle(context.Background(), private("вопрос"))

	assertTexts(t, f.out.texts(), "Начало ответа"+textTruncated)
}

func TestGroupChatsAreIgnored(t *testing.T) {
	f := newFixture()
	upd := private("привет")
	upd.Message.Chat.Type = models.ChatTypeGroup

	f.h.Handle(context.Background(), upd)

	if len(f.out.messages) != 0 || f.llm.Calls() != 0 {
		t.Error("сообщения из групп должны игнорироваться")
	}
}

func TestNonTextMessageGetsHint(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private(""))

	assertTexts(t, f.out.texts(), textOnlyText)
}

func TestUnknownCommandIsNotSentToModel(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("/weather"))

	assertTexts(t, f.out.texts(), textUnknownCommand)
	if f.llm.Calls() != 0 {
		t.Error("модель не должна вызываться")
	}
}

func TestStartListsCommands(t *testing.T) {
	f := newFixture()

	f.h.Handle(context.Background(), private("/start@student_ai_bot"))

	assertTexts(t, f.out.texts(), "Привет! Я AI-ассистент студента: отвечаю с помощью языковой модели и помню контекст диалога.\n\n"+
		"Режимы:\n/study — объяснение вопросов по программированию\n/translate — перевод текста на указанный язык\n"+
		"/review — поиск ошибок и замечания к фрагменту кода\n\nНастройки:\n/settings — режим, модель и temperature\n"+
		"/reset — очистить историю диалога\n\nАгент (погода, расписание, напоминания):\n/tools — какие действия доступны через MCP\n/timezone — часовой пояс для напоминаний\n/why — почему агент выбрал последнее действие\n\n"+
		"/city — город для сводки · /briefing_on и /briefing_off — согласие\n"+
		"/notifications — настройки уведомлений · /trace last — диагностика\n\n"+
		"Активный режим — «Учёба». Просто напишите сообщение.")
}
