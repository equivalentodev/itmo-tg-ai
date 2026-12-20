// Package config — единственное место чтения и проверки настроек приложения.
//
// Остальной код получает готовую проверенную структуру Config и не знает,
// откуда пришли значения: из файла .env, из переменных окружения Docker или из теста.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"itmo-tg-ai/internal/timeutil"
)

// Error — ошибка настройки. Сообщение никогда не содержит значение секрета,
// только имя параметра и подсказку, поэтому его можно печатать пользователю.
type Error struct{ msg string }

// Error реализует интерфейс error.
func (e *Error) Error() string { return e.msg }

// errorf — короткий конструктор Error в стиле fmt.Sprintf.
func errorf(format string, args ...any) error { return &Error{msg: fmt.Sprintf(format, args...)} }

// Config — все настройки приложения в уже разобранном виде (числа — числами,
// длительности — time.Duration, уровень логов — slog.Level).
type Config struct {
	// Telegram.
	BotToken         string // токен от @BotFather
	TelegramProxyURL string // необязательный прокси для запросов к Telegram

	// PostgreSQL.
	PostgresHost     string
	PostgresPort     int
	PostgresDB       string
	PostgresUser     string
	PostgresPassword string

	// Языковая модель.
	LLMBaseURL         string        // адрес OpenAI-совместимого API, например https://openrouter.ai/api/v1
	LLMAPIKey          string        // ключ доступа к API
	LLMModel           string        // имя модели
	LLMProxyURL        string        // необязательный прокси только для LLM API
	LLMTimeout         time.Duration // тайм-аут одной попытки запроса
	LLMMaxOutputTokens int           // лимит токенов в ответе модели
	LLMMaxRetries      int           // сколько раз повторять при временной ошибке

	// Ограничения контекста, передаваемого модели.
	HistoryMaxMessages int // сколько последних сообщений истории брать
	HistoryMaxChars    int // оценочный объём всего запроса в символах

	// Служебное.
	LogLevel   slog.Level // подробность логов
	HealthPort int        // порт /health на 127.0.0.1

	// MCP (ЛР2).
	MCPServerCommand string            // команда запуска MCP-сервера (stdio), например bin/mcp-server
	MCPTrustSecret   string            // секрет подписи владельца; пусто — бот сгенерирует при запуске
	MCPServerEnv     map[string]string // переменные, которые передаются серверу (без токена и ключа LLM)
	// AgentDefaultTimezone — по ней агент понимает «сегодня/завтра», пока пользователь
	// не задал свою зону. Для напоминаний не используется: там нужна зона пользователя.
	AgentDefaultTimezone string
}

// mcpServerKeys — какие настройки бот передаёт дочернему MCP-серверу.
// Принцип наименьших привилегий: BOT_TOKEN и LLM_API_KEY серверу не нужны.
var mcpServerKeys = []string{
	"POSTGRES_HOST", "POSTGRES_PORT", "POSTGRES_DB", "POSTGRES_USER", "POSTGRES_PASSWORD",
	"SCHEDULE_FILE", "WEATHER_GEOCODING_URL", "WEATHER_FORECAST_URL", "WEATHER_TIMEOUT_SECONDS",
	"LOG_LEVEL",
}

// Secrets возвращает значения, которые нельзя выводить в логи.
// Их получает логгер и заменяет на [скрыто] в каждой записи.
func (c Config) Secrets() []string {
	out := []string{c.BotToken, c.PostgresPassword, c.LLMAPIKey, c.TelegramProxyURL, c.LLMProxyURL, c.MCPTrustSecret}
	// Пароль внутри адреса прокси (http://user:ПАРОЛЬ@host) добавляем отдельно —
	// и в обычном виде, и в URL-кодированном (как он может встретиться в ошибке).
	for _, raw := range []string{c.TelegramProxyURL, c.LLMProxyURL} {
		if u, err := url.Parse(raw); err == nil && u.User != nil {
			if p, ok := u.User.Password(); ok {
				out = append(out, p, url.QueryEscape(p))
			}
		}
	}
	return out
}

// DatabaseURL собирает строку подключения. Не логируйте её: она содержит пароль.
// url.URL сам экранирует спецсимволы в пароле.
func (c Config) DatabaseURL() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.PostgresUser, c.PostgresPassword),
		Host:   fmt.Sprintf("%s:%d", c.PostgresHost, c.PostgresPort),
		Path:   "/" + c.PostgresDB,
	}
	return u.String()
}

// tokenRe — формат токена Telegram: «<цифры>:<не меньше 30 символов>».
var tokenRe = regexp.MustCompile(`^\d+:[A-Za-z0-9_-]{30,}$`)

// Load читает env-файл (если он есть) и переменные окружения процесса.
// Переменные процесса имеют приоритет над файлом.
func Load(envFile string) (Config, error) {
	values, err := readValues(envFile)
	if err != nil {
		return Config{}, err
	}
	return Parse(values)
}

// readValues собирает словарь «имя → значение» из файла и окружения процесса.
func readValues(envFile string) (map[string]string, error) {
	// Общий словарь «имя → значение» из обоих источников.
	values := make(map[string]string)

	// Источник 1: файл. Пустое имя (-env-file "") — файл не читаем (так в Docker).
	if envFile != "" {
		fileValues, err := godotenv.Read(envFile)
		// Отсутствие файла — не ошибка: настройки могут прийти из окружения.
		// А вот файл, который есть, но не читается, — ошибка.
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, errorf("%s: не удалось прочитать файл настроек.", envFile)
		}
		for k, v := range fileValues {
			values[k] = v
		}
	}

	// Источник 2: переменные окружения процесса. Записываются поверх файла,
	// поэтому `LOG_LEVEL=DEBUG make run` переопределяет значение из .env.
	for _, kv := range os.Environ() {
		// Режем «КЛЮЧ=значение» по первому «=». Пустые значения пропускаем,
		// чтобы случайный `export BOT_TOKEN=` не затёр токен из файла.
		if k, v, ok := strings.Cut(kv, "="); ok && v != "" {
			values[k] = v
		}
	}
	return values, nil
}

// Parse проверяет готовый набор значений. Используется в Load и в тестах
// (тесты передают словарь напрямую, без файлов и окружения).
func Parse(values map[string]string) (Config, error) {
	p := parser{values: values}

	// Шаг 1: достаём значения, подставляем значения по умолчанию, разбираем числа.
	// Ошибка разбора числа запоминается в p.err (первая из них) и проверяется ниже.
	c := Config{
		BotToken:         p.str("BOT_TOKEN", ""),
		TelegramProxyURL: p.str("TELEGRAM_PROXY_URL", ""),

		PostgresHost:     p.str("POSTGRES_HOST", "127.0.0.1"),
		PostgresPort:     p.intRange("POSTGRES_PORT", 5432, 1, 65535),
		PostgresDB:       p.str("POSTGRES_DB", "bot"),
		PostgresUser:     p.str("POSTGRES_USER", "bot"),
		PostgresPassword: p.str("POSTGRES_PASSWORD", ""),

		// Убираем завершающий «/», чтобы потом безопасно дописать /chat/completions.
		LLMBaseURL:         strings.TrimRight(p.str("LLM_BASE_URL", ""), "/"),
		LLMAPIKey:          p.str("LLM_API_KEY", ""),
		LLMModel:           p.str("LLM_MODEL", ""),
		LLMProxyURL:        p.str("LLM_PROXY_URL", ""),
		LLMTimeout:         time.Duration(p.intRange("LLM_TIMEOUT_SECONDS", 60, 1, 600)) * time.Second,
		LLMMaxOutputTokens: p.intRange("LLM_MAX_OUTPUT_TOKENS", 1024, 16, 32768),
		LLMMaxRetries:      p.intRange("LLM_MAX_RETRIES", 1, 0, 3),

		HistoryMaxMessages: p.intRange("HISTORY_MAX_MESSAGES", 20, 0, 200),
		HistoryMaxChars:    p.intRange("HISTORY_MAX_CHARS", 16000, 2000, 500000),

		HealthPort: p.intRange("HEALTH_PORT", 8080, 1, 65535),

		MCPServerCommand: p.str("MCP_SERVER_COMMAND", "bin/mcp-server"),
		MCPTrustSecret:   p.str("MCP_TRUST_SECRET", ""),
		MCPServerEnv:     map[string]string{},

		AgentDefaultTimezone: p.str("AGENT_DEFAULT_TIMEZONE", "Europe/Moscow"),
	}
	if p.err != nil {
		return Config{}, p.err
	}
	for _, k := range mcpServerKeys {
		if v := p.str(k, ""); v != "" {
			c.MCPServerEnv[k] = v
		}
	}
	if c.MCPTrustSecret != "" && len(c.MCPTrustSecret) < 32 {
		return Config{}, errorf("MCP_TRUST_SECRET: не короче 32 символов (или оставьте пустым — бот сгенерирует сам).")
	}
	if _, err := timeutil.LoadZone(c.AgentDefaultTimezone); err != nil {
		return Config{}, errorf("AGENT_DEFAULT_TIMEZONE: укажите зону IANA, например Europe/Moscow.")
	}

	// Шаг 2: проверяем обязательные значения и форматы.
	if !tokenRe.MatchString(c.BotToken) {
		return Config{}, errorf("BOT_TOKEN: укажите токен, полученный у BotFather.")
	}
	if c.PostgresPassword == "" {
		return Config{}, errorf("POSTGRES_PASSWORD: пароль базы данных не задан.")
	}
	if err := checkProxy("TELEGRAM_PROXY_URL", c.TelegramProxyURL); err != nil {
		return Config{}, err
	}
	if err := checkProxy("LLM_PROXY_URL", c.LLMProxyURL); err != nil {
		return Config{}, err
	}
	// Адрес API: только http/https, с хостом, без логина/пароля и query-параметров —
	// ключ должен лежать в LLM_API_KEY, а не в адресе.
	if u, err := url.Parse(c.LLMBaseURL); c.LLMBaseURL == "" || err != nil ||
		(u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return Config{}, errorf("LLM_BASE_URL: укажите адрес OpenAI-совместимого API, например https://api.openai.com/v1 (без ключа в адресе).")
	}
	if c.LLMAPIKey == "" {
		return Config{}, errorf("LLM_API_KEY: ключ доступа к LLM API не задан.")
	}
	if c.LLMModel == "" {
		return Config{}, errorf("LLM_MODEL: укажите имя модели, например gpt-4.1-mini.")
	}

	// Шаг 3: уровень логов.
	level, err := parseLevel(p.str("LOG_LEVEL", "INFO"))
	if err != nil {
		return Config{}, err
	}
	c.LogLevel = level
	return c, nil
}

// parseLevel — уровень логов из строки в slog.Level. WARNING и CRITICAL оставлены
// для совместимости с названиями из исходного Python-шаблона.
func parseLevel(raw string) (slog.Level, error) {
	switch strings.ToUpper(raw) {
	case "DEBUG":
		return slog.LevelDebug, nil
	case "INFO":
		return slog.LevelInfo, nil
	case "WARNING", "WARN":
		return slog.LevelWarn, nil
	case "ERROR", "CRITICAL":
		return slog.LevelError, nil
	}
	return 0, errorf("LOG_LEVEL: используйте DEBUG, INFO, WARNING или ERROR.")
}

// checkProxy проверяет адрес прокси: пусто (без прокси) или http/socks5://host:port.
// В сообщении об ошибке только имя параметра — сам адрес может содержать пароль.
func checkProxy(key, raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "socks5") || u.Hostname() == "" ||
		u.Port() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errorf("%s: нужен http://host:port или socks5://host:port; при необходимости добавьте user:password@.", key)
	}
	return nil
}

// parser — помощник для Parse: читает значения из словаря и копит первую ошибку,
// чтобы не проверять err после каждого поля.
type parser struct {
	values map[string]string
	err    error
}

// str возвращает значение без пробелов по краям или def, если значение пустое.
func (p *parser) str(key, def string) string {
	if v := strings.TrimSpace(p.values[key]); v != "" {
		return v
	}
	return def
}

// intRange разбирает целое число и проверяет диапазон [lo, hi].
// При ошибке запоминает её (если это первая) и возвращает значение по умолчанию.
func (p *parser) intRange(key string, def, lo, hi int) int {
	raw := p.str(key, strconv.Itoa(def))
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		if p.err == nil {
			p.err = errorf("%s: нужно целое число от %d до %d.", key, lo, hi)
		}
		return def
	}
	return n
}

// ---- ЛР2: настройки MCP-сервера и агента ----

// MCPServer — настройки процесса cmd/mcp-server. Отдельная структура: серверу
// не нужны (и не передаются) токен Telegram и ключ LLM.
type MCPServer struct {
	PostgresHost     string
	PostgresPort     int
	PostgresDB       string
	PostgresUser     string
	PostgresPassword string

	ScheduleFile        string        // путь к обезличенному расписанию
	WeatherGeocodingURL string        // геокодер Open-Meteo
	WeatherForecastURL  string        // прогноз Open-Meteo
	WeatherTimeout      time.Duration // тайм-аут одного HTTP-запроса

	TrustSecret string // MCP_TRUST_SECRET: общий с ботом секрет подписи владельца
	DevOwnerID  int64  // MCP_DEV_OWNER_ID: только для MCP Inspector на тестовой БД
	LogLevel    slog.Level
}

// DatabaseURL — строка подключения MCP-сервера (та же база, что у бота).
func (c MCPServer) DatabaseURL() string {
	return Config{PostgresHost: c.PostgresHost, PostgresPort: c.PostgresPort, PostgresDB: c.PostgresDB,
		PostgresUser: c.PostgresUser, PostgresPassword: c.PostgresPassword}.DatabaseURL()
}

// Secrets — значения, которые логгер сервера заменяет на [скрыто].
func (c MCPServer) Secrets() []string { return []string{c.PostgresPassword, c.TrustSecret} }

// LoadMCPServer читает настройки MCP-сервера (файл, затем окружение процесса).
func LoadMCPServer(envFile string) (MCPServer, error) {
	values, err := readValues(envFile)
	if err != nil {
		return MCPServer{}, err
	}
	return ParseMCPServer(values)
}

// ParseMCPServer проверяет настройки MCP-сервера.
func ParseMCPServer(values map[string]string) (MCPServer, error) {
	p := parser{values: values}
	c := MCPServer{
		PostgresHost:     p.str("POSTGRES_HOST", "127.0.0.1"),
		PostgresPort:     p.intRange("POSTGRES_PORT", 5432, 1, 65535),
		PostgresDB:       p.str("POSTGRES_DB", "bot"),
		PostgresUser:     p.str("POSTGRES_USER", "bot"),
		PostgresPassword: p.str("POSTGRES_PASSWORD", ""),

		ScheduleFile:        p.str("SCHEDULE_FILE", "data/schedule.json"),
		WeatherGeocodingURL: p.str("WEATHER_GEOCODING_URL", "https://geocoding-api.open-meteo.com/v1/search"),
		WeatherForecastURL:  p.str("WEATHER_FORECAST_URL", "https://api.open-meteo.com/v1/forecast"),
		WeatherTimeout:      time.Duration(p.intRange("WEATHER_TIMEOUT_SECONDS", 5, 1, 60)) * time.Second,

		TrustSecret: p.str("MCP_TRUST_SECRET", ""),
		DevOwnerID:  int64(p.intRange("MCP_DEV_OWNER_ID", 0, 0, 1<<53)),
	}
	if p.err != nil {
		return MCPServer{}, p.err
	}
	for key, raw := range map[string]string{"WEATHER_GEOCODING_URL": c.WeatherGeocodingURL, "WEATHER_FORECAST_URL": c.WeatherForecastURL} {
		if u, err := url.Parse(raw); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return MCPServer{}, errorf("%s: нужен http(s)-адрес.", key)
		}
	}
	if c.TrustSecret != "" && len(c.TrustSecret) < 32 {
		return MCPServer{}, errorf("MCP_TRUST_SECRET: не короче 32 символов (или оставьте пустым — бот сгенерирует сам).")
	}
	level, err := parseLevel(p.str("LOG_LEVEL", "INFO"))
	if err != nil {
		return MCPServer{}, err
	}
	c.LogLevel = level
	return c, nil
}
