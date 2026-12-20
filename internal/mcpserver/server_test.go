package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/trust"
)

// ---- Фикстуры ----

// Фиксированное «сейчас» эксперимента: понедельник 12.10.2026 09:00 МСК.
var testNow = time.Date(2026, 10, 12, 9, 0, 0, 0, time.FixedZone("MSK", 3*3600))

const testSchedule = `{
  "timezone": "Europe/Moscow",
  "lessons": [
    {"date": "2026-10-12", "start": "11:30", "end": "13:00", "title": "Технологии ИИ в разработке ПО", "location": "ауд. 2304"},
    {"date": "2026-10-12", "start": "09:50", "end": "11:20", "title": "Базы данных", "location": "ауд. 1410"},
    {"date": "2026-10-18", "start": "10:00", "end": "11:30", "title": "Английский язык", "location": "онлайн"},
    {"date": "2026-12-31", "start": "10:00", "end": "11:30", "title": "Консультация", "location": "ауд. 1101"},
    {"date": "2027-01-02", "start": "10:00", "end": "11:30", "title": "Экзамен", "location": "ауд. 1101"}
  ]
}`

func mustSchedule(t *testing.T) *Schedule {
	t.Helper()
	s, err := ParseSchedule([]byte(testSchedule))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeOpenMeteo — httptest-сервер с ответами геокодера и прогноза.
type fakeOpenMeteo struct {
	geo      map[string]string // name → JSON ответа геокодера
	forecast string            // JSON прогноза
	status   int               // != 0 — вернуть этот HTTP-статус
	delay    time.Duration     // задержка ответа (тайм-аут)
	mu       sync.Mutex
	calls    int
}

func (f *fakeOpenMeteo) start(t *testing.T) *WeatherClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		f.mu.Unlock()
		if f.delay > 0 {
			select {
			case <-time.After(f.delay):
			case <-r.Context().Done():
				return
			}
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/geo") {
			body, ok := f.geo[r.URL.Query().Get("name")]
			if !ok {
				body = `{"generationtime_ms": 0.1}` // так Open-Meteo отвечает «ничего не найдено»
			}
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(f.forecast))
	}))
	t.Cleanup(srv.Close)
	c := NewWeatherClient(srv.URL+"/geo", srv.URL+"/forecast", 200*time.Millisecond, 1)
	return c
}

const geoKazan = `{"results":[{"name":"Казань","latitude":55.79,"longitude":49.12,"country":"Россия","country_code":"RU","admin1":"Татарстан","population":1104738}]}`
const geoMoscowMany = `{"results":[
 {"name":"Москва","latitude":55.75,"longitude":37.61,"country":"Россия","country_code":"RU","admin1":"Москва","population":10381222},
 {"name":"Москва","latitude":46.73,"longitude":-117.0,"country":"США","country_code":"US","admin1":"Айдахо","population":25435},
 {"name":"Москва","latitude":57.0,"longitude":34.0,"country":"Россия","country_code":"RU","admin1":"Тверская область","population":120}
]}`
const forecastOK = `{"timezone":"Europe/Moscow","utc_offset_seconds":10800,
 "current":{"time":"2026-10-12T09:00","interval":900,"temperature_2m":7.3,"weather_code":3,"wind_speed_10m":4.1}}`

// connect поднимает сервер и клиента в памяти — как настоящая MCP-сессия, но без процесса.
func connect(t *testing.T, d Deps) *mcp.ClientSession {
	t.Helper()
	if d.Now == nil {
		d.Now = func() time.Time { return testNow }
	}
	if d.Schedule == nil {
		d.Schedule = mustSchedule(t)
	}
	srv, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any, meta mcp.Meta) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args, Meta: meta})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	var out map[string]any
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(raw, &out)
	}
	return res, out
}

func errText(res *mcp.CallToolResult) string {
	if len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

// ---- Обнаружение ----

func TestServerListsToolsAndResource(t *testing.T) {
	// Arrange
	cs := connect(t, Deps{Weather: &WeatherClient{}})

	// Act
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Assert: три инструмента, у каждого inputSchema без лишних полей и outputSchema.
	got := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		got[tool.Name] = tool
	}
	for _, name := range []string{ToolWeather, ToolSchedule, ToolAddReminder} {
		tool, ok := got[name]
		if !ok {
			t.Fatalf("нет инструмента %s", name)
		}
		in, _ := json.Marshal(tool.InputSchema)
		out, _ := json.Marshal(tool.OutputSchema)
		if !strings.Contains(string(in), `"additionalProperties":false`) || tool.OutputSchema == nil {
			t.Errorf("%s: inputSchema=%s outputSchema=%s", name, in, out)
		}
	}
	if !got[ToolWeather].Annotations.ReadOnlyHint || got[ToolAddReminder].Annotations.ReadOnlyHint {
		t.Error("пометки чтение/изменение не соответствуют инструментам")
	}
	if len(res.Resources) != 1 || res.Resources[0].URI != ResourceWeek {
		t.Errorf("ресурсы: %+v", res.Resources)
	}
}

// ---- get_weather (тесты 1–3) ----

func TestWeatherOK(t *testing.T) {
	// Arrange
	om := &fakeOpenMeteo{geo: map[string]string{"Казань": geoKazan}, forecast: forecastOK}
	cs := connect(t, Deps{Weather: om.start(t)})

	// Act
	res, out := call(t, cs, ToolWeather, map[string]any{"city": "  Казань "}, nil)

	// Assert: точные значимые поля из ответа сервиса.
	if res.IsError {
		t.Fatalf("ошибка: %s", errText(res))
	}
	want := map[string]any{"status": "ok", "city": "Казань", "country": "Россия", "region": "Татарстан",
		"temperature_c": 7.3, "weather_code": 3.0, "conditions": "пасмурно", "wind_speed": 4.1,
		"wind_speed_unit": "m/s", "observed_at": "2026-10-12T09:00:00+03:00", "timezone": "Europe/Moscow"}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %v, want %v", k, out[k], v)
		}
	}
}

func TestWeatherAmbiguousCityAsksToChoose(t *testing.T) {
	// Arrange: три «Москвы», одна — посёлок на 120 жителей.
	om := &fakeOpenMeteo{geo: map[string]string{"Москва": geoMoscowMany}, forecast: forecastOK}
	cs := connect(t, Deps{Weather: om.start(t)})

	// Act
	_, out := call(t, cs, ToolWeather, map[string]any{"city": "Москва"}, nil)
	_, picked := call(t, cs, ToolWeather, map[string]any{"city": "Москва, Тверская область"}, nil)

	// Assert: в списке все три места, а уточнение региона однозначно выбирает посёлок.
	if out["status"] != "ambiguous" || len(out["candidates"].([]any)) != 3 || out["temperature_c"] != nil {
		t.Fatalf("ожидалась неоднозначность из 3 вариантов: %v", out)
	}
	c := out["candidates"].([]any)[1].(map[string]any)
	if c["country"] != "США" || c["region"] != "Айдахо" {
		t.Errorf("вариант без страны/региона: %v", c)
	}
	small := out["candidates"].([]any)[2].(map[string]any)
	if small["country"] != "Россия" || small["region"] != "Тверская область" {
		t.Errorf("посёлок отсутствует среди вариантов: %v", small)
	}
	if picked["status"] != "ok" || picked["region"] != "Тверская область" {
		t.Errorf("с уточнением: %v", picked)
	}
}

func TestWeatherCityNotFound(t *testing.T) {
	om := &fakeOpenMeteo{forecast: forecastOK}
	cs := connect(t, Deps{Weather: om.start(t)})

	res, _ := call(t, cs, ToolWeather, map[string]any{"city": "Ыыыкск"}, nil)

	if !res.IsError || !strings.HasPrefix(errText(res), "city_not_found") {
		t.Fatalf("ожидалась city_not_found: %v %q", res.IsError, errText(res))
	}
}

func TestWeatherTimeoutAndBadResponse(t *testing.T) {
	cases := map[string]struct {
		om   *fakeOpenMeteo
		code string
	}{
		"тайм-аут":           {&fakeOpenMeteo{delay: time.Second}, "weather_timeout"},
		"HTTP 503":           {&fakeOpenMeteo{status: 503}, "weather_unavailable"},
		"не JSON":            {&fakeOpenMeteo{geo: map[string]string{"Казань": "<html>"}}, "weather_bad_response"},
		"нет полей прогноза": {&fakeOpenMeteo{geo: map[string]string{"Казань": geoKazan}, forecast: `{"current":{}}`}, "weather_bad_response"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cs := connect(t, Deps{Weather: c.om.start(t)})

			res, out := call(t, cs, ToolWeather, map[string]any{"city": "Казань"}, nil)

			if !res.IsError || !strings.HasPrefix(errText(res), c.code) || out != nil {
				t.Fatalf("ожидалась %s без данных: %q %v", c.code, errText(res), out)
			}
		})
	}
	// Временные ошибки повторяются ровно один раз (чтение безопасно повторять).
	om := &fakeOpenMeteo{status: 503}
	cs := connect(t, Deps{Weather: om.start(t)})
	call(t, cs, ToolWeather, map[string]any{"city": "Казань"}, nil)
	if om.calls != 2 {
		t.Errorf("запросов к сервису: %d, want 2 (1 попытка + 1 повтор)", om.calls)
	}
}

func TestWeatherRejectsBadArguments(t *testing.T) {
	cs := connect(t, Deps{Weather: &WeatherClient{}})
	for name, args := range map[string]map[string]any{
		"пустой":       {"city": "   "},
		"длинный":      {"city": strings.Repeat("а", 101)},
		"лишнее поле":  {"city": "Казань", "url": "http://evil"},
		"нет city":     {},
		"не та строка": {"city": 5},
	} {
		res, _ := call(t, cs, ToolWeather, args, nil)
		if !res.IsError {
			t.Errorf("%s: аргументы должны быть отклонены", name)
		}
	}
}

// ---- get_schedule (тесты 4–6) ----

func TestScheduleFound(t *testing.T) {
	cs := connect(t, Deps{Weather: &WeatherClient{}})

	res, out := call(t, cs, ToolSchedule, map[string]any{"date": "2026-10-12"}, nil)

	if res.IsError {
		t.Fatal(errText(res))
	}
	lessons := out["lessons"].([]any)
	first := lessons[0].(map[string]any)
	// Отсортировано по времени начала, все четыре поля на месте.
	if len(lessons) != 2 || first["start"] != "09:50" || first["end"] != "11:20" ||
		first["title"] != "Базы данных" || first["location"] != "ауд. 1410" || out["timezone"] != "Europe/Moscow" {
		t.Fatalf("занятия: %v", out)
	}
}

func TestScheduleEmpty(t *testing.T) {
	cs := connect(t, Deps{Weather: &WeatherClient{}})

	res, out := call(t, cs, ToolSchedule, map[string]any{"date": "2026-10-13"}, nil)

	// Пустой список — корректный результат, а не ошибка и не null.
	if res.IsError || out["date"] != "2026-10-13" {
		t.Fatalf("%v %v", res.IsError, out)
	}
	if lessons, ok := out["lessons"].([]any); !ok || len(lessons) != 0 {
		t.Fatalf("lessons = %#v, want []", out["lessons"])
	}
}

func TestScheduleBadDate(t *testing.T) {
	cs := connect(t, Deps{Weather: &WeatherClient{}})
	for _, d := range []string{"12.10.2026", "2026-02-30", "завтра", "../../etc/passwd"} {
		res, _ := call(t, cs, ToolSchedule, map[string]any{"date": d}, nil)
		if !res.IsError {
			t.Errorf("%q: ожидалась ошибка формата", d)
		}
	}
	// Путь к файлу передать нельзя: лишнее поле отклоняется схемой.
	res, _ := call(t, cs, ToolSchedule, map[string]any{"date": "2026-10-12", "file": "/etc/passwd"}, nil)
	if !res.IsError {
		t.Error("поле file должно быть отклонено")
	}
}

// ---- Ресурс недели (тест 12) ----

func TestCurrentWeekResource(t *testing.T) {
	cases := []struct {
		now          time.Time
		start, end   string
		lessonsOnDay map[string]int
	}{
		{testNow, "2026-10-12", "2026-10-18", map[string]int{"2026-10-12": 2, "2026-10-18": 1}},
		// Граница года: неделя 28.12.2026–03.01.2027.
		{time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), "2026-12-28", "2027-01-03",
			map[string]int{"2026-12-31": 1, "2027-01-02": 1}},
	}
	for _, c := range cases {
		now := c.now
		cs := connect(t, Deps{Weather: &WeatherClient{}, Now: func() time.Time { return now }})

		res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: ResourceWeek})
		if err != nil {
			t.Fatal(err)
		}
		var w Week
		if err := json.Unmarshal([]byte(res.Contents[0].Text), &w); err != nil {
			t.Fatal(err)
		}
		if w.WeekStart != c.start || w.WeekEnd != c.end || len(w.Days) != 7 {
			t.Errorf("%s: %s–%s, дней %d", now, w.WeekStart, w.WeekEnd, len(w.Days))
		}
		for _, d := range w.Days {
			if len(d.Lessons) != c.lessonsOnDay[d.Date] {
				t.Errorf("%s: занятий %d, want %d", d.Date, len(d.Lessons), c.lessonsOnDay[d.Date])
			}
		}
	}
}

// ---- add_reminder: доверенный контекст и валидация (тест 8) ----

type memReminders struct {
	mu   sync.Mutex
	rows map[string]domain.Reminder
}

func (m *memReminders) AddReminder(_ context.Context, chatID int64, key, text string, at time.Time, tz string) (domain.Reminder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = map[string]domain.Reminder{}
	}
	if r, ok := m.rows[key]; ok {
		r.Created = false
		return r, nil
	}
	r := domain.Reminder{ID: int64(len(m.rows) + 1), ChatID: chatID, Text: text, RemindAt: at, Timezone: tz, Created: true}
	m.rows[key] = r
	return r, nil
}

func ownerMeta(chatID int64, action string) mcp.Meta {
	tok := trust.Sign("s3cret", trust.Claims{ChatID: chatID, ActionID: action, Timezone: "Europe/Moscow"}, testNow, time.Minute)
	return mcp.Meta{trust.MetaKey: tok}
}

func TestAddReminderRejectsUntrustedContext(t *testing.T) {
	// Arrange: сервер с секретом, как в рабочей конфигурации.
	repo := &memReminders{}
	cs := connect(t, Deps{Weather: &WeatherClient{}, Reminders: repo, TrustSecret: s3cret})
	args := map[string]any{"text": "сдать отчёт", "remind_at": "2026-10-13T18:30:00+03:00"}
	forged := trust.Sign("wrong", trust.Claims{ChatID: 1, ActionID: "a", Timezone: "UTC"}, testNow, time.Minute)

	cases := map[string]struct {
		args map[string]any
		meta mcp.Meta
	}{
		"без _meta (как MCP Inspector)": {args, nil},
		"чужая подпись":                 {args, mcp.Meta{trust.MetaKey: forged}},
		"владелец в аргументах":         {map[string]any{"text": "x", "remind_at": "2026-10-13T18:30:00+03:00", "owner": 1}, ownerMeta(1, "a")},
		"chat_id в аргументах":          {map[string]any{"text": "x", "remind_at": "2026-10-13T18:30:00+03:00", "chat_id": 1}, ownerMeta(1, "a")},
	}
	for name, c := range cases {
		// Act
		res, _ := call(t, cs, ToolAddReminder, c.args, c.meta)
		// Assert
		if !res.IsError {
			t.Errorf("%s: вызов должен быть отклонён", name)
		}
	}
	if len(repo.rows) != 0 {
		t.Fatalf("создано напоминаний: %d", len(repo.rows))
	}
}

const s3cret = "s3cret"

func TestAddReminderValidation(t *testing.T) {
	repo := &memReminders{}
	cs := connect(t, Deps{Weather: &WeatherClient{}, Reminders: repo, TrustSecret: s3cret})
	for name, args := range map[string]map[string]any{
		"пустой текст":     {"text": "  ", "remind_at": "2026-10-13T18:30:00+03:00"},
		"длинный текст":    {"text": strings.Repeat("я", 501), "remind_at": "2026-10-13T18:30:00+03:00"},
		"прошедшее время":  {"text": "отчёт", "remind_at": "2026-10-12T08:59:00+03:00"},
		"время без зоны":   {"text": "отчёт", "remind_at": "2026-10-13T18:30:00"},
		"не дата":          {"text": "отчёт", "remind_at": "завтра в 18:30"},
		"нет текста вовсе": {"remind_at": "2026-10-13T18:30:00+03:00"},
	} {
		res, _ := call(t, cs, ToolAddReminder, args, ownerMeta(42, name))
		if !res.IsError {
			t.Errorf("%s: должно быть отклонено", name)
		}
	}
	if len(repo.rows) != 0 {
		t.Fatalf("создано напоминаний: %d", len(repo.rows))
	}
}

func TestAddReminderOKAndIdempotent(t *testing.T) {
	repo := &memReminders{}
	cs := connect(t, Deps{Weather: &WeatherClient{}, Reminders: repo, TrustSecret: s3cret})
	args := map[string]any{"text": " отправить отчёт ", "remind_at": "2026-10-13T15:30:00Z"}

	_, first := call(t, cs, ToolAddReminder, args, ownerMeta(42, "action-1"))
	_, again := call(t, cs, ToolAddReminder, args, ownerMeta(42, "action-1"))

	// Время нормализовано в зону пользователя, повтор того же действия — та же запись.
	if first["created"] != true || first["remind_at"] != "2026-10-13T18:30:00+03:00" ||
		first["timezone"] != "Europe/Moscow" || first["text"] != "отправить отчёт" {
		t.Fatalf("первый вызов: %v", first)
	}
	if again["created"] != false || again["reminder_id"] != first["reminder_id"] || len(repo.rows) != 1 {
		t.Fatalf("повтор: %v, записей %d", again, len(repo.rows))
	}
}

func TestAddReminderDevOwnerForInspector(t *testing.T) {
	// MCP_DEV_OWNER_ID — только для ручной проверки на тестовой БД.
	repo := &memReminders{}
	cs := connect(t, Deps{Weather: &WeatherClient{}, Reminders: repo, TrustSecret: s3cret, DevOwnerID: 999})

	res, out := call(t, cs, ToolAddReminder, map[string]any{"text": "тест", "remind_at": "2026-10-13T18:30:00+03:00"}, nil)

	if res.IsError || out["created"] != true || repo.rows["dev:2026-10-13T18:30:00+03:00:тест"].ChatID != 999 {
		t.Fatalf("%q %v", errText(res), out)
	}
}
