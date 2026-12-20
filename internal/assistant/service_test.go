package assistant_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"itmo-tg-ai/internal/assistant"
	. "itmo-tg-ai/internal/assistant/assistanttest"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/llm"
	"itmo-tg-ai/internal/modes"
)

const (
	alice int64 = 1001
	bob   int64 = 2002
)

func newService(limits assistant.Limits) (*assistant.Service, *MemStore, *FakeLLM) {
	store, fake := NewMemStore(), &FakeLLM{}
	return assistant.NewService(store, fake, limits, nil), store, fake
}

var wide = assistant.Limits{MaxMessages: 20, MaxChars: 100_000}

// Сценарий 1: сообщение уходит модели с инструкцией активного режима,
// историей в исходном порядке и temperature пользователя.
func TestAskSendsActiveModeInstructionHistoryAndParams(t *testing.T) {
	// Arrange
	ctx := context.Background()
	svc, store, fake := newService(wide)
	if _, err := svc.SwitchMode(ctx, alice, "translate"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetTemperature(ctx, alice, "0.3"); err != nil {
		t.Fatal(err)
	}
	store.Seed(alice, User("на английский: кот"), Assistant("cat"))

	// Act
	reply, err := svc.Ask(ctx, alice, "на английский: собака", "req-1")

	// Assert
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if reply.Text != "ответ модели" {
		t.Errorf("reply = %q", reply.Text)
	}
	req := fake.Last()
	mode, _ := modes.Get("translate")
	want := append(mode.Messages(), User("на английский: кот"), Assistant("cat"), User("на английский: собака"))
	if !reflect.DeepEqual(req.Messages, want) {
		t.Errorf("messages =\n%#v\nwant\n%#v", req.Messages, want)
	}
	if req.Messages[0].Role != domain.RoleSystem || !strings.Contains(req.Messages[0].Content, "переводчик") {
		t.Errorf("первое сообщение должно быть инструкцией режима translate")
	}
	if req.Temperature != 0.3 || req.RequestID != "req-1" {
		t.Errorf("temperature=%v request_id=%q", req.Temperature, req.RequestID)
	}
	if got := store.History(alice); len(got) != 4 || !reflect.DeepEqual(got[3], Assistant("ответ модели")) {
		t.Errorf("история после ответа = %#v", got)
	}
}

func TestFirstContactUsesStudyMode(t *testing.T) {
	svc, _, fake := newService(wide)

	_, err := svc.Ask(context.Background(), alice, "что такое замыкание?", "r")

	if err != nil {
		t.Fatal(err)
	}
	study, _ := modes.Get("study")
	if got := fake.Last().Messages[0].Content; got != study.SystemPrompt {
		t.Errorf("по умолчанию должен использоваться режим study")
	}
	if fake.Last().Temperature != domain.DefaultTemperature {
		t.Errorf("temperature = %v", fake.Last().Temperature)
	}
}

// Сценарий 2: истории двух пользователей не смешиваются.
func TestHistoriesOfTwoUsersAreIsolated(t *testing.T) {
	// Arrange
	ctx := context.Background()
	svc, store, fake := newService(wide)
	fake.Reply = func(req llm.Request) (llm.Response, error) {
		return llm.Response{Text: "re: " + req.Messages[len(req.Messages)-1].Content}, nil
	}

	// Act
	_, _ = svc.Ask(ctx, alice, "вопрос Алисы", "r1")
	_, _ = svc.Ask(ctx, bob, "вопрос Боба", "r2")
	_, err := svc.Ask(ctx, alice, "второй вопрос Алисы", "r3")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range fake.Last().Messages {
		if strings.Contains(m.Content, "Боба") {
			t.Fatalf("в запрос Алисы попало сообщение Боба: %q", m.Content)
		}
	}
	wantBob := []domain.Message{User("вопрос Боба"), Assistant("re: вопрос Боба")}
	if got := store.History(bob); !reflect.DeepEqual(got, wantBob) {
		t.Errorf("история Боба = %#v", got)
	}
	if got := len(store.History(alice)); got != 4 {
		t.Errorf("у Алисы %d сообщений, ожидалось 4", got)
	}
}

// Сценарий 3: при превышении лимита отбрасываются самые старые сообщения,
// текущий запрос сохраняется, порядок не нарушается.
func TestAskTrimsOldestHistoryKeepingCurrentRequest(t *testing.T) {
	// Arrange
	study, _ := modes.Get("study")
	fixed := len([]rune(study.SystemPrompt))
	// Бюджет: инструкция + текущий запрос (5 символов) + 25 символов истории.
	svc, store, fake := newService(assistant.Limits{MaxMessages: 20, MaxChars: fixed + 5 + 25})
	store.Seed(alice,
		User("q1-старое-1"), Assistant("a1-старое-1"), // по 11 символов
		User("q2-ок"), Assistant("a2-ок"), // по 5
		User("q3-ок"), Assistant("a3-ок"),
	)

	// Act
	_, err := svc.Ask(context.Background(), alice, "новое", "r")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.Message{
		{Role: domain.RoleSystem, Content: study.SystemPrompt},
		User("q2-ок"), Assistant("a2-ок"), User("q3-ок"), Assistant("a3-ок"),
		User("новое"),
	}
	if got := fake.Last().Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("messages =\n%#v\nwant\n%#v", got, want)
	}
}

func TestTrimHistory(t *testing.T) {
	h := []domain.Message{
		User("u1"), Assistant("a1"), User("u2"), Assistant("a2"), User("u3"), Assistant("a3"),
	}
	tests := []struct {
		name        string
		maxMessages int
		maxChars    int
		want        []domain.Message
	}{
		{"всё помещается", 10, 100, h},
		{"лимит по числу сообщений", 4, 100, h[2:]},
		{"нечётный лимит не оставляет ответ без вопроса", 3, 100, h[4:]},
		{"лимит по объёму", 10, 5, h[4:]},
		{"ничего не помещается", 10, 1, []domain.Message{}},
		{"история выключена", 0, 100, []domain.Message{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := assistant.TrimHistory(h, tt.maxMessages, tt.maxChars)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestAskRejectsMessageLongerThanBudget(t *testing.T) {
	study, _ := modes.Get("study")
	svc, _, fake := newService(assistant.Limits{MaxMessages: 20, MaxChars: len([]rune(study.SystemPrompt)) + 10})

	_, err := svc.Ask(context.Background(), alice, strings.Repeat("я", 11), "r")

	var tooLong *assistant.InputTooLongError
	if !errors.As(err, &tooLong) || tooLong.MaxChars != 10 {
		t.Fatalf("err = %v, want InputTooLongError{10}", err)
	}
	if fake.Calls() != 0 {
		t.Errorf("модель не должна вызываться")
	}
}

// Сценарий 4: смена режима очищает историю и сохраняет новый режим.
func TestSwitchModeClearsHistoryAndSavesMode(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := newService(wide)
	store.Seed(alice, User("старый вопрос"), Assistant("старый ответ"))
	store.Seed(bob, User("вопрос Боба"), Assistant("ответ Бобу"))

	mode, err := svc.SwitchMode(ctx, alice, "review")

	if err != nil || mode.ID != "review" {
		t.Fatalf("SwitchMode = %v, %v", mode.ID, err)
	}
	st, _ := store.GetSettings(ctx, alice)
	if st.Mode != "review" {
		t.Errorf("mode = %q", st.Mode)
	}
	if got := store.History(alice); len(got) != 0 {
		t.Errorf("история не очищена: %#v", got)
	}
	if got := store.History(bob); len(got) != 2 {
		t.Errorf("история Боба затронута: %#v", got)
	}
}

// Сценарий 5: /reset очищает только историю вызвавшего пользователя.
func TestResetClearsOnlyCallerHistoryAndKeepsSettings(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := newService(wide)
	_, _ = svc.SwitchMode(ctx, alice, "translate")
	_, _ = svc.SetTemperature(ctx, alice, "1.0")
	store.Seed(alice, User("a"), Assistant("b"))
	store.Seed(bob, User("c"), Assistant("d"))

	err := svc.Reset(ctx, alice)

	if err != nil {
		t.Fatal(err)
	}
	if got := store.History(alice); len(got) != 0 {
		t.Errorf("история Алисы = %#v", got)
	}
	if got := store.History(bob); len(got) != 2 {
		t.Errorf("история Боба = %#v", got)
	}
	st, _ := store.GetSettings(ctx, alice)
	if st.Mode != "translate" || st.Temperature != 1.0 {
		t.Errorf("настройки изменились: %+v", st)
	}
}

// Сценарий 6 на уровне сервиса: недопустимое значение не сохраняется.
func TestSetTemperatureAcceptsAllowedAndRejectsOthers(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := newService(wide)

	got, err := svc.SetTemperature(ctx, alice, "0,3")
	if err != nil || got != 0.3 {
		t.Fatalf("0,3: %v, %v", got, err)
	}
	for _, bad := range []string{"0.5", "2", "-1", "abc", "", "0.30"} {
		if _, err := svc.SetTemperature(ctx, alice, bad); !errors.Is(err, assistant.ErrInvalidTemperature) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	st, _ := store.GetSettings(ctx, alice)
	if st.Temperature != 0.3 {
		t.Errorf("temperature = %v, want 0.3", st.Temperature)
	}
}

// Сценарий 7 на уровне сервиса: ошибка модели возвращается, история не меняется.
func TestLLMErrorIsReturnedAndNothingIsSaved(t *testing.T) {
	svc, store, fake := newService(wide)
	fake.Reply = func(llm.Request) (llm.Response, error) {
		return llm.Response{}, &llm.Error{Kind: llm.ErrTimeout}
	}

	_, err := svc.Ask(context.Background(), alice, "вопрос", "r")

	var llmErr *llm.Error
	if !errors.As(err, &llmErr) || llmErr.Kind != llm.ErrTimeout {
		t.Fatalf("err = %v", err)
	}
	if got := store.History(alice); len(got) != 0 {
		t.Errorf("при ошибке ничего не сохраняется, история = %#v", got)
	}
}

func TestAnswerIsNotSavedIfHistoryWasResetDuringRequest(t *testing.T) {
	ctx := context.Background()
	svc, store, fake := newService(wide)
	fake.Reply = func(llm.Request) (llm.Response, error) {
		_ = store.ResetHistory(ctx, alice) // пользователь нажал /reset, пока модель думала
		return llm.Response{Text: "запоздалый ответ"}, nil
	}

	reply, err := svc.Ask(ctx, alice, "вопрос", "r")

	if err != nil || reply.Text != "запоздалый ответ" {
		t.Fatalf("reply=%q err=%v", reply.Text, err)
	}
	if got := store.History(alice); len(got) != 0 {
		t.Errorf("ответ попал в очищенную историю: %#v", got)
	}
}
