// Package logging настраивает slog и скрывает секреты в каждой записи.
//
// Цепочка: log.Info(...) → redactingHandler (маскирует секреты) → TextHandler
// (форматирует key=value) → stderr. Даже если в лог по ошибке попадёт
// ошибка с токеном внутри, на выходе будет [скрыто].
package logging

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// hidden — чем заменяется секрет.
const hidden = "[скрыто]"

// Учётные данные внутри URL прокси и токен в пути Telegram Bot API.
// Это страховка на случай секрета, которого нет в списке (например, чужой токен).
var (
	urlCredsRe = regexp.MustCompile(`((?:https?|socks5)://)[^\s/@]+:[^\s/@]+@`) // http://user:pass@
	botTokenRe = regexp.MustCompile(`bot\d+:[A-Za-z0-9_-]{30,}`)                // /bot123:ABC.../
)

// Redactor заменяет известные секреты и их типовые формы на [скрыто].
type Redactor struct{ secrets []string }

// NewRedactor готовит список секретов: без пустых строк и повторов.
func NewRedactor(secrets []string) *Redactor {
	var uniq []string
	for _, s := range secrets {
		if s != "" && !slices.Contains(uniq, s) {
			uniq = append(uniq, s)
		}
	}
	// Длинные значения заменяем первыми, чтобы не оставить хвост секрета.
	// Пример: если прокси-URL содержит пароль, сначала заменится весь URL.
	slices.SortFunc(uniq, func(a, b string) int { return len(b) - len(a) })
	return &Redactor{secrets: uniq}
}

// Redact возвращает строку, в которой все секреты заменены на [скрыто].
func (r *Redactor) Redact(s string) string {
	// 1. Известные значения (токен, ключ, пароль БД...).
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, hidden)
	}
	// 2. Любые user:password@ в URL.
	s = urlCredsRe.ReplaceAllString(s, "${1}"+hidden+"@")
	// 3. Любой токен Telegram в пути запроса.
	return botTokenRe.ReplaceAllString(s, "bot"+hidden)
}

// New создаёт логгер, который пропускает сообщение и все атрибуты через Redactor.
func New(w io.Writer, level slog.Level, secrets []string) *slog.Logger {
	base := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(&redactingHandler{next: base, r: NewRedactor(secrets)})
}

// redactingHandler — «обёртка» над другим slog.Handler: чистит запись и
// передаёт её дальше. Реализует интерфейс slog.Handler (4 метода ниже).
type redactingHandler struct {
	next slog.Handler // настоящий форматтер (TextHandler)
	r    *Redactor
}

// Enabled — писать ли запись этого уровня. Решает следующий хендлер (по LOG_LEVEL).
func (h *redactingHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

// Handle вызывается для каждой записи: чистим сообщение и все атрибуты.
func (h *redactingHandler) Handle(ctx context.Context, rec slog.Record) error {
	// slog.Record нельзя менять на месте — собираем новую запись.
	out := slog.NewRecord(rec.Time, rec.Level, h.r.Redact(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.attr(a))
		return true // продолжить перебор
	})
	return h.next.Handle(ctx, out)
}

// WithAttrs вызывается при log.With(...): атрибуты чистим один раз сразу.
func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = h.attr(a)
	}
	return &redactingHandler{next: h.next.WithAttrs(clean), r: h.r}
}

// WithGroup вызывается при log.WithGroup(...): просто передаём дальше.
func (h *redactingHandler) WithGroup(name string) slog.Handler {
	return &redactingHandler{next: h.next.WithGroup(name), r: h.r}
}

// attr чистит один атрибут в зависимости от типа его значения.
func (h *redactingHandler) attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve() // раскрываем «ленивые» значения (LogValuer)
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.r.Redact(v.String()))
	case slog.KindGroup:
		// Группа атрибутов — чистим каждый рекурсивно.
		group := v.Group()
		clean := make([]any, len(group))
		for i, g := range group {
			clean[i] = h.attr(g)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		// error и прочие значения превращаем в строку, чтобы проверить их текст.
		if v.Any() == nil {
			return a
		}
		return slog.String(a.Key, h.r.Redact(v.String()))
	default:
		// Числа, bool, время, длительности — секретов в них быть не может.
		return slog.Attr{Key: a.Key, Value: v}
	}
}
