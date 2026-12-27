package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// WeatherClient получает текущую погоду через Open-Meteo:
// сначала геокодирование названия, затем текущие значения для координат.
// Выбор сервиса: бесплатный, без ключа, геокодер возвращает страну, регион,
// и часовой пояс — этого хватает, чтобы различить одноимённые города.
type WeatherClient struct {
	GeocodingURL string        // https://geocoding-api.open-meteo.com/v1/search
	ForecastURL  string        // https://api.open-meteo.com/v1/forecast
	HTTP         *http.Client  // без тайм-аута: он задаётся на каждую попытку
	Timeout      time.Duration // тайм-аут одной попытки
	Retries      int           // повторы только для чтения и только при временной ошибке
}

// NewWeatherClient — клиент с адресами Open-Meteo по умолчанию.
func NewWeatherClient(geoURL, forecastURL string, timeout time.Duration, retries int) *WeatherClient {
	return &WeatherClient{
		GeocodingURL: geoURL, ForecastURL: forecastURL,
		HTTP:    &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()},
		Timeout: timeout, Retries: retries,
	}
}

// Place — найденный населённый пункт.
type Place struct {
	Name      string  `json:"name"`
	Country   string  `json:"country"`
	Region    string  `json:"region"`
	Latitude  float64 `json:"-"`
	Longitude float64 `json:"-"`
}

// Weather — текущая погода в точке.
type Weather struct {
	TemperatureC float64
	WeatherCode  int
	WindSpeed    float64
	ObservedAt   time.Time
	Timezone     string
}

func (w Weather) Conditions() string { return conditions(w.WeatherCode) }

// Ошибки с кодами, которые видит MCP-клиент (текст ошибки начинается с кода).
var (
	ErrCityNotFound       = &ToolError{Code: "city_not_found", Msg: "населённый пункт не найден"}
	ErrWeatherTimeout     = &ToolError{Code: "weather_timeout", Msg: "погодный сервис не ответил вовремя"}
	ErrWeatherUnavailable = &ToolError{Code: "weather_unavailable", Msg: "погодный сервис недоступен"}
	ErrWeatherBadResponse = &ToolError{Code: "weather_bad_response", Msg: "погодный сервис вернул некорректный ответ"}
)

// FindPlaces ищет населённый пункт. Запрос может содержать уточнение через запятую:
// "Тбилиси, Грузия", "Москва, Россия". Возвращает одного или несколько кандидатов;
// выбирать среди нескольких должен пользователь.
func (w *WeatherClient) FindPlaces(ctx context.Context, query string) ([]Place, error) {
	name, qualifier, _ := strings.Cut(query, ",")
	name, qualifier = strings.TrimSpace(name), strings.TrimSpace(qualifier)
	if name == "" {
		return nil, ErrCityNotFound
	}
	q := url.Values{"name": {name}, "count": {"10"}, "language": {"ru"}, "format": {"json"}}
	var resp struct {
		Results []struct {
			Name        string   `json:"name"`
			Latitude    *float64 `json:"latitude"`
			Longitude   *float64 `json:"longitude"`
			Country     string   `json:"country"`
			CountryCode string   `json:"country_code"`
			Admin1      string   `json:"admin1"`
		} `json:"results"`
	}
	if err := w.getJSON(ctx, w.GeocodingURL+"?"+q.Encode(), &resp); err != nil {
		return nil, err
	}

	var all []Place
	for _, r := range resp.Results {
		if r.Latitude == nil || r.Longitude == nil || r.Name == "" {
			return nil, ErrWeatherBadResponse
		}
		// Уточнение должно совпасть со страной, её кодом или регионом.
		if qualifier != "" && !matches(qualifier, r.Country, r.Admin1) && !strings.EqualFold(qualifier, r.CountryCode) {
			continue
		}
		all = append(all, Place{Name: r.Name, Country: r.Country, Region: r.Admin1,
			Latitude: *r.Latitude, Longitude: *r.Longitude})
	}
	if len(all) == 0 {
		return nil, ErrCityNotFound
	}

	// Одноимённые — точное совпадение названия (без регистра, ё = е).
	var exact []Place
	for _, p := range all {
		if normalize(p.Name) == normalize(name) {
			exact = append(exact, p)
		}
	}
	if len(exact) == 0 {
		exact = all // геокодер нашёл похожее название (например, другую форму слова)
	}
	// Дубли одного и того же места (одинаковые страна и регион) схлопываем.
	seen := map[string]bool{}
	var out []Place
	for _, p := range exact {
		key := normalize(p.Name + "|" + p.Country + "|" + p.Region)
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// Current — текущая погода в точке.
func (w *WeatherClient) Current(ctx context.Context, p Place) (Weather, error) {
	q := url.Values{
		"latitude":        {fmt.Sprintf("%.4f", p.Latitude)},
		"longitude":       {fmt.Sprintf("%.4f", p.Longitude)},
		"current":         {"temperature_2m,weather_code,wind_speed_10m"},
		"wind_speed_unit": {"ms"},
		"timezone":        {"auto"},
	}
	var resp struct {
		Timezone         string `json:"timezone"`
		UTCOffsetSeconds *int   `json:"utc_offset_seconds"`
		Current          *struct {
			Time        string   `json:"time"`
			Temperature *float64 `json:"temperature_2m"`
			WeatherCode *int     `json:"weather_code"`
			WindSpeed   *float64 `json:"wind_speed_10m"`
		} `json:"current"`
	}
	if err := w.getJSON(ctx, w.ForecastURL+"?"+q.Encode(), &resp); err != nil {
		return Weather{}, err
	}
	c := resp.Current
	if c == nil || c.Temperature == nil || c.WeatherCode == nil || c.WindSpeed == nil ||
		resp.UTCOffsetSeconds == nil || resp.Timezone == "" {
		return Weather{}, ErrWeatherBadResponse
	}
	// Время наблюдения приходит без смещения ("2026-10-12T09:00") в зоне точки.
	zone := time.FixedZone(resp.Timezone, *resp.UTCOffsetSeconds)
	observed, err := time.ParseInLocation("2006-01-02T15:04", c.Time, zone)
	if err != nil {
		return Weather{}, ErrWeatherBadResponse
	}
	return Weather{TemperatureC: *c.Temperature, WeatherCode: *c.WeatherCode, WindSpeed: *c.WindSpeed,
		ObservedAt: observed, Timezone: resp.Timezone}, nil
}

// getJSON — GET с тайм-аутом на попытку и повтором только временных ошибок.
// Погода — операция чтения, поэтому повтор безопасен.
func (w *WeatherClient) getJSON(ctx context.Context, u string, out any) error {
	var err error
	for attempt := 0; attempt <= w.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ErrWeatherTimeout
			case <-time.After(300 * time.Millisecond):
			}
		}
		err = w.getOnce(ctx, u, out)
		if err == nil || (err != ErrWeatherTimeout && err != ErrWeatherUnavailable) {
			return err
		}
	}
	return err
}

func (w *WeatherClient) getOnce(ctx context.Context, u string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return ErrWeatherUnavailable
	}
	resp, err := w.HTTP.Do(req)
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return ErrWeatherTimeout
		}
		return ErrWeatherUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrWeatherTimeout
		}
		return ErrWeatherUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return ErrWeatherUnavailable
	}
	if err := json.Unmarshal(body, out); err != nil {
		return ErrWeatherBadResponse
	}
	return nil
}

func normalize(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "ё", "е")
}

func matches(qualifier string, fields ...string) bool {
	q := normalize(qualifier)
	for _, f := range fields {
		if f != "" && strings.Contains(normalize(f), q) {
			return true
		}
	}
	return false
}

// conditions — описание погодных условий по коду WMO (используется Open-Meteo).
func conditions(code int) string {
	switch {
	case code == 0:
		return "ясно"
	case code == 1:
		return "преимущественно ясно"
	case code == 2:
		return "переменная облачность"
	case code == 3:
		return "пасмурно"
	case code == 45 || code == 48:
		return "туман"
	case code >= 51 && code <= 57:
		return "морось"
	case code >= 61 && code <= 67:
		return "дождь"
	case code >= 71 && code <= 77:
		return "снег"
	case code >= 80 && code <= 82:
		return "ливень"
	case code == 85 || code == 86:
		return "снегопад"
	case code >= 95:
		return "гроза"
	default:
		return "неизвестно"
	}
}
