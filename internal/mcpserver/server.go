// Package mcpserver — собственный MCP-сервер ЛР2: три инструмента и один ресурс.
//
//   - get_weather   — текущая погода (чтение, Open-Meteo);
//   - get_schedule  — занятия на дату из обезличенного файла (чтение);
//   - add_reminder  — создание напоминания (изменение; владелец — только из
//     подписанного доверенного контекста, см. internal/trust);
//   - schedule://current-week — расписание текущей недели (ресурс, чтение).
//
// Схемы входа и выхода публикуются через стандартное обнаружение MCP
// (tools/list), результат возвращается в structuredContent. Сервер сам повторно
// проверяет аргументы: описание схемы — подсказка модели, а не граница безопасности.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/timeutil"
	"itmo-tg-ai/internal/trust"
)

// Имена инструментов и URI ресурса.
const (
	ToolWeather     = "get_weather"
	ToolSchedule    = "get_schedule"
	ToolAddReminder = "add_reminder"
	ResourceWeek    = "schedule://current-week"
)

// ToolError — ожидаемая ошибка инструмента. Текст для клиента: "код: сообщение".
type ToolError struct{ Code, Msg string }

func (e *ToolError) Error() string { return e.Code + ": " + e.Msg }

func invalid(format string, args ...any) error {
	return &ToolError{Code: "invalid_arguments", Msg: fmt.Sprintf(format, args...)}
}

// ErrUntrusted — вызов add_reminder без доверенного контекста владельца.
var ErrUntrusted = &ToolError{Code: "untrusted_context",
	Msg: "владелец напоминания не подтверждён приложением; прямой вызов запрещён"}

// WeatherProvider — граница с погодным сервисом (в тестах — заглушка или httptest).
type WeatherProvider interface {
	FindPlaces(ctx context.Context, query string) ([]Place, error)
	Current(ctx context.Context, p Place) (Weather, error)
}

// ReminderRepo — граница с хранилищем напоминаний (storage.ReminderStore).
type ReminderRepo interface {
	AddReminder(ctx context.Context, chatID int64, actionKey, text string, remindAt time.Time, tz string) (domain.Reminder, error)
}

// Deps — зависимости сервера.
type Deps struct {
	Materials   bool
	Weather     WeatherProvider
	Schedule    *Schedule
	Reminders   ReminderRepo     // nil — add_reminder возвращает ошибку (сервер без БД)
	TrustSecret string           // общий секрет с ботом (MCP_TRUST_SECRET)
	DevOwnerID  int64            // только для MCP Inspector на тестовой БД; 0 — выключено
	Now         func() time.Time // часы; в тестах фиксированные
	Log         *slog.Logger
}

// ---- Входные и выходные структуры (из них выводятся JSON Schema) ----

type weatherIn struct {
	City string `json:"city" jsonschema:"Название населённого пункта. Добавляй страну или регион через запятую только если пользователь явно указал их в запросе. Примеры: «Санкт-Петербург», «Тбилиси, Грузия»."`
}

// WeatherOut — результат get_weather. status=ok — данные о погоде,
// status=ambiguous — несколько одноимённых мест, нужно выбрать одно.
type WeatherOut struct {
	Status        string   `json:"status" jsonschema:"ok — погода получена; ambiguous — нужно уточнить место"`
	City          string   `json:"city,omitempty"`
	Country       string   `json:"country,omitempty"`
	Region        string   `json:"region,omitempty"`
	TemperatureC  *float64 `json:"temperature_c,omitempty" jsonschema:"температура воздуха, °C"`
	WeatherCode   *int     `json:"weather_code,omitempty" jsonschema:"код погоды WMO"`
	Conditions    string   `json:"conditions,omitempty" jsonschema:"описание погодных условий"`
	WindSpeed     *float64 `json:"wind_speed,omitempty"`
	WindSpeedUnit string   `json:"wind_speed_unit,omitempty" jsonschema:"единица скорости ветра: m/s"`
	ObservedAt    string   `json:"observed_at,omitempty" jsonschema:"время наблюдения, RFC 3339 со смещением"`
	Timezone      string   `json:"timezone,omitempty" jsonschema:"часовой пояс данных (IANA)"`
	Candidates    []Place  `json:"candidates,omitempty" jsonschema:"варианты при status=ambiguous"`
}

type scheduleIn struct {
	Date string `json:"date" jsonschema:"дата в формате YYYY-MM-DD"`
}

// ScheduleOut — результат get_schedule.
type ScheduleOut struct {
	Date     string   `json:"date"`
	Timezone string   `json:"timezone"`
	Lessons  []Lesson `json:"lessons" jsonschema:"занятия по времени начала; пустой список — занятий нет"`
}

type reminderIn struct {
	Text     string `json:"text" jsonschema:"текст напоминания без слов «напомни» и без даты"`
	RemindAt string `json:"remind_at" jsonschema:"момент напоминания, ISO 8601 с часовым поясом пользователя, например 2026-10-13T18:30:00+03:00"`
}

// ReminderOut — результат add_reminder.
type ReminderOut struct {
	ReminderID int64  `json:"reminder_id"`
	Text       string `json:"text"`
	RemindAt   string `json:"remind_at" jsonschema:"нормализованное время в зоне пользователя, RFC 3339"`
	Timezone   string `json:"timezone"`
	Created    bool   `json:"created" jsonschema:"false — напоминание с тем же подтверждённым действием уже существовало"`
}

// New создаёт MCP-сервер со всеми инструментами и ресурсом.
func New(d Deps) (*mcp.Server, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	h := &handlers{d: d}
	srv := mcp.NewServer(&mcp.Implementation{Name: "itmo-tg-ai-tools", Version: "2.0.0"}, &mcp.ServerOptions{
		Instructions: "Инструменты учебного ассистента: погода, расписание занятий и напоминания. " +
			"add_reminder вызывается приложением только после подтверждения пользователя.",
	})

	// Схемы строятся из структур и дополняются ограничениями.
	weatherSchema, err := inputSchema[weatherIn](func(s *jsonschema.Schema) {
		p := s.Properties["city"]
		p.MinLength, p.MaxLength = jsonschema.Ptr(1), jsonschema.Ptr(100)
		p.Pattern = `\S`
	})
	if err != nil {
		return nil, err
	}
	scheduleSchema, err := inputSchema[scheduleIn](func(s *jsonschema.Schema) {
		s.Properties["date"].Pattern = `^\d{4}-\d{2}-\d{2}$`
	})
	if err != nil {
		return nil, err
	}
	reminderSchema, err := inputSchema[reminderIn](func(s *jsonschema.Schema) {
		p := s.Properties["text"]
		p.MinLength, p.MaxLength = jsonschema.Ptr(1), jsonschema.Ptr(500)
		p.Pattern = `\S`
		// Обязательное смещение (+03:00 или Z) — время без зоны не принимается.
		s.Properties["remind_at"].Pattern = `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`
	})
	if err != nil {
		return nil, err
	}
	weatherOut, err := outputSchema[WeatherOut](func(s *jsonschema.Schema) {
		s.Properties["status"].Enum = []any{"ok", "ambiguous"}
	})
	if err != nil {
		return nil, err
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:  ToolWeather,
		Title: "Текущая погода",
		Description: "Текущая погода в населённом пункте: температура (°C), условия, ветер (м/с), время наблюдения. " +
			"Используй для любых вопросов о погоде сейчас или сегодня. Если вернулся status=ambiguous, " +
			"попроси пользователя выбрать один из вариантов, не выбирай сам.",
		InputSchema:  weatherSchema,
		OutputSchema: weatherOut,
		Annotations:  &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: jsonschema.Ptr(true)},
	}, h.weather)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  ToolSchedule,
		Title: "Расписание занятий",
		Description: "Занятия пользователя на одну дату (YYYY-MM-DD): время, предмет, аудитория. " +
			"Дату вычисляй из текущей даты пользователя («сегодня», «завтра», «в воскресенье»). " +
			"Пустой список означает, что занятий нет.",
		InputSchema: scheduleSchema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: jsonschema.Ptr(false)},
	}, h.schedule)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  ToolAddReminder,
		Title: "Создать напоминание",
		Description: "Создаёт напоминание пользователю на будущий момент времени. Требует подтверждения " +
			"пользователя: приложение покажет параметры и выполнит вызов только после нажатия кнопки. " +
			"Если время или текст неизвестны («вечером», «как-нибудь»), не вызывай — уточни у пользователя.",
		InputSchema: reminderSchema,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint: false, IdempotentHint: true,
			DestructiveHint: jsonschema.Ptr(false), OpenWorldHint: jsonschema.Ptr(false),
		},
	}, h.addReminder)

	srv.AddResource(&mcp.Resource{
		URI:         ResourceWeek,
		Name:        "current-week",
		Title:       "Расписание текущей недели",
		Description: "Занятия с понедельника по воскресенье текущей недели, сгруппированные по датам.",
		MIMEType:    "application/json",
	}, h.week)
	if d.Materials {
		if err := registerMaterials(srv); err != nil {
			return nil, err
		}
	}
	return srv, nil
}

// inputSchema выводит схему из структуры и применяет ограничения.
// jsonschema.For делает все поля без omitempty обязательными и запрещает лишние
// поля (additionalProperties: false) — поэтому, например, "owner" будет отклонён.
func inputSchema[T any](tweak func(*jsonschema.Schema)) (*jsonschema.Schema, error) {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		return nil, err
	}
	tweak(s)
	return s, nil
}

func outputSchema[T any](tweak func(*jsonschema.Schema)) (*jsonschema.Schema, error) {
	return inputSchema[T](tweak)
}

type handlers struct{ d Deps }

func (h *handlers) weather(ctx context.Context, _ *mcp.CallToolRequest, in weatherIn) (*mcp.CallToolResult, WeatherOut, error) {
	city := strings.TrimSpace(in.City)
	if n := utf8.RuneCountInString(city); n < 1 || n > 100 {
		return nil, WeatherOut{}, invalid("city: от 1 до 100 символов")
	}
	places, err := h.d.Weather.FindPlaces(ctx, city)
	if err != nil {
		return nil, WeatherOut{}, toolErr(err)
	}
	if len(places) > 1 {
		if len(places) > 5 {
			places = places[:5]
		}
		return nil, WeatherOut{Status: "ambiguous", Candidates: places}, nil
	}
	p := places[0]
	w, err := h.d.Weather.Current(ctx, p)
	if err != nil {
		return nil, WeatherOut{}, toolErr(err)
	}
	return nil, WeatherOut{
		Status: "ok", City: p.Name, Country: p.Country, Region: p.Region,
		TemperatureC: &w.TemperatureC, WeatherCode: &w.WeatherCode, Conditions: conditions(w.WeatherCode),
		WindSpeed: &w.WindSpeed, WindSpeedUnit: "m/s",
		ObservedAt: w.ObservedAt.Format(time.RFC3339), Timezone: w.Timezone,
	}, nil
}

func (h *handlers) schedule(_ context.Context, _ *mcp.CallToolRequest, in scheduleIn) (*mcp.CallToolResult, ScheduleOut, error) {
	if _, err := timeutil.ParseDate(in.Date); err != nil {
		return nil, ScheduleOut{}, invalid("date: %v", err)
	}
	return nil, ScheduleOut{Date: in.Date, Timezone: h.d.Schedule.Location.String(),
		Lessons: h.d.Schedule.Lessons(in.Date)}, nil
}

func (h *handlers) addReminder(ctx context.Context, req *mcp.CallToolRequest, in reminderIn) (*mcp.CallToolResult, ReminderOut, error) {
	// 1. Владелец — только из подписанного _meta, никогда из аргументов.
	claims, err := h.owner(req, in)
	if err != nil {
		h.d.Log.Warn("add_reminder: отклонён вызов без доверенного контекста")
		return nil, ReminderOut{}, err
	}
	if h.d.Reminders == nil {
		return nil, ReminderOut{}, &ToolError{Code: "storage_unavailable", Msg: "хранилище напоминаний недоступно"}
	}
	// 2. Повторная проверка аргументов.
	text := strings.TrimSpace(in.Text)
	if n := utf8.RuneCountInString(text); n < 1 || n > 500 {
		return nil, ReminderOut{}, invalid("text: от 1 до 500 символов")
	}
	loc, err := timeutil.LoadZone(claims.Timezone)
	if err != nil {
		return nil, ReminderOut{}, invalid("timezone: неизвестная зона")
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(in.RemindAt))
	if err != nil {
		return nil, ReminderOut{}, invalid("remind_at: нужен ISO 8601 с часовым поясом")
	}
	if !at.After(h.d.Now()) {
		return nil, ReminderOut{}, invalid("remind_at: время уже прошло")
	}
	// 3. Запись. Повтор с тем же действием вернёт существующую запись.
	r, err := h.d.Reminders.AddReminder(ctx, claims.ChatID, claims.ActionID, text, at, loc.String())
	if err != nil {
		h.d.Log.Error("add_reminder: ошибка хранилища", "error", err)
		return nil, ReminderOut{}, &ToolError{Code: "storage_error", Msg: "не удалось сохранить напоминание"}
	}
	h.d.Log.Info("add_reminder: выполнено", "created", r.Created)
	return nil, ReminderOut{ReminderID: r.ID, Text: r.Text, RemindAt: r.RemindAt.In(loc).Format(time.RFC3339),
		Timezone: loc.String(), Created: r.Created}, nil
}

// owner извлекает владельца из _meta. Режим DevOwnerID нужен только для ручной
// проверки через MCP Inspector на тестовой базе: ключ действия тогда выводится
// из аргументов, чтобы повтор того же вызова тоже не создавал дубликат.
func (h *handlers) owner(req *mcp.CallToolRequest, in reminderIn) (trust.Claims, error) {
	token, _ := req.Params.GetMeta()[trust.MetaKey].(string)
	if token == "" && h.d.DevOwnerID != 0 {
		return trust.Claims{ChatID: h.d.DevOwnerID, Timezone: h.d.Schedule.Location.String(),
			ActionID: "dev:" + in.RemindAt + ":" + in.Text}, nil
	}
	c, err := trust.Verify(h.d.TrustSecret, token, h.d.Now())
	if err != nil {
		return trust.Claims{}, ErrUntrusted
	}
	return c, nil
}

func (h *handlers) week(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if req.Params.URI != ResourceWeek {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	raw, err := json.Marshal(h.d.Schedule.CurrentWeek(h.d.Now()))
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
		{URI: ResourceWeek, MIMEType: "application/json", Text: string(raw)},
	}}, nil
}

// toolErr оставляет ToolError как есть, остальное прячет за общим кодом.
func toolErr(err error) error {
	var te *ToolError
	if errors.As(err, &te) {
		return te
	}
	return &ToolError{Code: "internal_error", Msg: "внутренняя ошибка инструмента"}
}
