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
}

// Secrets возвращает значения, которые нельзя выводить в логи.
// Их получает логгер и заменяет на [скрыто] в каждой записи.
func (c Config) Secrets() []string {
	out := []string{c.BotToken, c.PostgresPassword, c.LLMAPIKey, c.TelegramProxyURL, c.LLMProxyURL}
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
	// Общий словарь «имя → значение» из обоих источников.
	values := make(map[string]string)

	// Источник 1: файл. Пустое имя (-env-file "") — файл не читаем (так в Docker).
	if envFile != "" {
		fileValues, err := godotenv.Read(envFile)
		// Отсутствие файла — не ошибка: настройки могут прийти из окружения.
		// А вот файл, который есть, но не читается, — ошибка.
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, errorf("%s: не удалось прочитать файл настроек.", envFile)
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
	return Parse(values)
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
	}
	if p.err != nil {
		return Config{}, p.err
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

	// Шаг 3: уровень логов из строки в slog.Level. WARNING и CRITICAL оставлены
	// для совместимости с названиями из исходного Python-шаблона.
	switch strings.ToUpper(p.str("LOG_LEVEL", "INFO")) {
	case "DEBUG":
		c.LogLevel = slog.LevelDebug
	case "INFO":
		c.LogLevel = slog.LevelInfo
	case "WARNING", "WARN":
		c.LogLevel = slog.LevelWarn
	case "ERROR", "CRITICAL":
		c.LogLevel = slog.LevelError
	default:
		return Config{}, errorf("LOG_LEVEL: используйте DEBUG, INFO, WARNING или ERROR.")
	}
	return c, nil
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
