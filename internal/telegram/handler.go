// Package telegram принимает обновления Telegram и превращает их в вызовы сервиса.
// Здесь нет SQL, HTTP-запросов к модели и текстов промптов.
//
// handler.go — что делать с каждым сообщением; bot.go — связь с Bot API;
// texts.go — все тексты для пользователя; split.go — разбиение длинных ответов.
package telegram

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/assistant"
	"itmo-tg-ai/internal/domain"
	"itmo-tg-ai/internal/modes"
	"itmo-tg-ai/internal/trace"
)

// Button — inline-кнопка под сообщением: надпись и данные, которые придут в callback.
type Button struct{ Text, Data string }

// Sender — исходящие вызовы Bot API; в тестах подменяется записывающей заглушкой.
// Благодаря этому интерфейсу обработчик можно тестировать без настоящего Telegram.
type Sender interface {
	SendText(ctx context.Context, chatID int64, text string, buttons [][]Button) error
	// SendFormatted отправляет текст с entities (блоки кода). parse_mode не используется.
	SendFormatted(ctx context.Context, chatID int64, text string, entities []Entity) error
	SendTyping(ctx context.Context, chatID int64) error
	AnswerCallback(ctx context.Context, callbackID, text string) error
}

// temperaturePrefix — префикс данных кнопок выбора temperature: "temp:0.3".
const temperaturePrefix = "temp:"

// Кнопки подтверждения напоминания: "rem:ok:<uuid>" / "rem:no:<uuid>" (до 64 байт).
const (
	confirmPrefix = "rem:ok:"
	cancelPrefix  = "rem:no:"
)

// Handler обрабатывает входящие updates: команды, обычный текст и нажатия кнопок.
type Handler struct {
	svc        *assistant.Service // бизнес-логика
	send       Sender             // отправка ответов
	log        *slog.Logger
	askTimeout time.Duration // максимум на ответ модели вместе с повторами
	// typingEvery — период повтора статуса «печатает» (Telegram сбрасывает его через ~5 с).
	typingEvery time.Duration
}

// NewHandler создаёт обработчик. send может быть nil — тогда его задают позже через SetSender.
func NewHandler(svc *assistant.Service, send Sender, log *slog.Logger, askTimeout time.Duration) *Handler {
	return &Handler{svc: svc, send: send, log: log, askTimeout: askTimeout, typingEvery: 4 * time.Second}
}

// SetSender задаёт отправителя после создания бота: бот и обработчик ссылаются друг на друга.
func (h *Handler) SetSender(s Sender) { h.send = s }

// Handle — точка входа для каждого update. Библиотека вызывает её в отдельной
// горутине, поэтому сообщения разных пользователей обрабатываются параллельно.
func (h *Handler) Handle(ctx context.Context, upd *models.Update) {
	// Случайный ID запроса: по нему в логе связываются все записи одного сообщения
	// (команда, вызов модели, ошибка) без записи Telegram ID пользователя.
	reqID := newRequestID()
	log := h.log.With("request_id", reqID)
	// Паника в обработчике не должна уронить весь бот — ловим и пишем в лог.
	defer func() {
		if r := recover(); r != nil {
			log.Error("паника в обработчике", "panic", r)
		}
	}()
	switch {
	case upd.Message != nil: // обычное сообщение или команда
		h.onMessage(ctx, log, reqID, upd.ID, upd.Message)
	case upd.CallbackQuery != nil: // нажатие inline-кнопки
		h.onCallback(ctx, log, reqID, upd.CallbackQuery)
	}
}

// onMessage — сортировка входящего сообщения: группа / не текст / команда / вопрос.
func (h *Handler) onMessage(ctx context.Context, log *slog.Logger, reqID string, updateID int64, msg *models.Message) {
	if msg.Chat.Type != models.ChatTypePrivate {
		return // бот работает только в личных чатах
	}
	// В личном чате ID чата совпадает с ID пользователя — по нему разделяем данные.
	chatID := msg.Chat.ID
	if msg.From != nil {
		if err := h.svc.RememberPrivateChat(ctx, msg.From.ID, chatID); err != nil {
			log.Warn("не удалось сохранить адрес доставки", "code", "destination_unavailable")
		}
	}
	if msg.Text == "" {
		// Фото, стикер, голосовое — текста нет.
		h.reply(ctx, log, chatID, textOnlyText, nil)
		return
	}
	if cmd, args, ok := parseCommand(msg.Text); ok {
		// Команды обрабатывает код, а не модель: в LLM они не отправляются.
		log.Info("команда", "command", cmd)
		h.onCommand(ctx, log, chatID, cmd, args)
		return
	}
	h.onText(ctx, log, reqID, updateID, chatID, msg.Text)
}

// onCommand выполняет команды /start, /settings, /reset и переключение режимов.
func (h *Handler) onCommand(ctx context.Context, log *slog.Logger, chatID int64, cmd, args string) {
	switch cmd {
	case "start", "help":
		// Нужен активный режим, чтобы показать его в приветствии.
		_, mode, err := h.svc.Settings(ctx, chatID)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		h.reply(ctx, log, chatID, startText(mode), nil)
	case "settings":
		// «/settings 0.3» — сразу установить значение.
		if args != "" {
			h.setTemperature(ctx, log, chatID, args)
			return
		}
		// «/settings» без аргумента — показать настройки и кнопки выбора.
		st, mode, err := h.svc.Settings(ctx, chatID)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		h.reply(ctx, log, chatID, settingsText(st, mode, h.svc.Model()), temperatureButtons())
	case "reset":
		if err := h.svc.Reset(ctx, chatID); err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		// Перечитываем настройки, чтобы подтвердить: режим и temperature сохранены.
		st, mode, err := h.svc.Settings(ctx, chatID)
		if err != nil {
			h.fail(ctx, log, chatID, err)
			return
		}
		h.reply(ctx, log, chatID, resetText(st, mode), nil)
	case "tools":
		h.onTools(ctx, log, chatID)
	case "city", "briefing_on", "briefing_off", "notifications", "trace":
		h.onNotificationCommand(ctx, log, chatID, cmd, args)
	case "timezone":
		h.onTimezone(ctx, log, chatID, args)
	case "why":
		h.onWhy(ctx, log, chatID)
	default:
		// Имя команды совпадает с ID режима (/study, /translate, /review) — переключаем.
		if _, ok := modes.Get(cmd); ok {
			mode, err := h.svc.SwitchMode(ctx, chatID, cmd)
			if err != nil {
				h.fail(ctx, log, chatID, err)
				return
			}
			h.reply(ctx, log, chatID, mode.Confirmation+"\nИстория предыдущего режима очищена.", nil)
			return
		}
		h.reply(ctx, log, chatID, textUnknownCommand, nil)
	}
}

// setTemperature обрабатывает «/settings <значение>».
func (h *Handler) setTemperature(ctx context.Context, log *slog.Logger, chatID int64, raw string) {
	t, err := h.svc.SetTemperature(ctx, chatID, strings.TrimSpace(raw))
	if errors.Is(err, assistant.ErrInvalidTemperature) {
		h.reply(ctx, log, chatID, textBadTemperature, nil)
		return
	}
	if err != nil {
		h.fail(ctx, log, chatID, err)
		return
	}
	h.reply(ctx, log, chatID, temperatureSetText(t), nil)
}

// onText — обычный вопрос: отправить модели и вернуть ответ пользователю.
func (h *Handler) onText(ctx context.Context, log *slog.Logger, reqID string, updateID, chatID int64, text string) {
	ctx, finishTrace := h.svc.StartTrace(ctx, chatID, reqID, "user_query")
	delivered := false
	defer func() { finishTrace(delivered) }()
	// Общий срок на весь ответ, включая повторы запроса к модели.
	ctx, cancel := context.WithTimeout(ctx, h.askTimeout)
	defer cancel()
	// Пока модель думает, в чате висит «печатает…».
	stopTyping := h.typing(ctx, chatID)
	reply, err := h.svc.AskUpdate(ctx, chatID, updateID, text, reqID)
	stopTyping()
	if err != nil {
		h.fail(ctx, log, chatID, err)
		return
	}
	// Подготовленное напоминание: параметры и кнопки подтверждения.
	if reply.Confirm != nil {
		delivered = h.reply(ctx, log, chatID, reply.Text, confirmButtons(reply.Confirm.ID))
		return
	}
	out := reply.Text
	if reply.Truncated {
		out += textTruncated
	}
	// Код из ответа оформляется блоками; ответ длиннее 4096 символов уходит
	// несколькими сообщениями по порядку.
	for _, part := range FormatParts(out, MaxMessageLen) {
		if !h.replyFormatted(ctx, log, chatID, part) {
			return // не отправляем следующие части, если порядок уже нарушен
		}
	}
	delivered = true
}

// replyFormatted отправляет часть ответа с блоками кода. Если Telegram отклонил
// разметку, отправляет тот же текст без неё — ответ пользователь получит в любом случае.
func (h *Handler) replyFormatted(ctx context.Context, log *slog.Logger, chatID int64, part Part) bool {
	if len(part.Entities) == 0 {
		return h.reply(ctx, log, chatID, part.Text, nil)
	}
	ctx, end := trace.Begin(ctx, "telegram", "send_formatted")
	if err := h.send.SendFormatted(ctx, chatID, part.Text, part.Entities); err != nil {
		end(trace.Span{Status: "failed", Code: "telegram_error"})
		log.Warn("не удалось отправить с форматированием, отправляю без него", "error", err)
		return h.reply(ctx, log, chatID, part.Text, nil)
	}
	end(trace.Span{})
	return true
}

// onCallback — нажатие кнопки: temperature (/settings) или подтверждение напоминания.
func (h *Handler) onCallback(ctx context.Context, log *slog.Logger, reqID string, cq *models.CallbackQuery) {
	msg := cq.Message.Message
	// Принимаем только кнопки из личного чата этого же пользователя.
	// Данные кнопки приходят от клиента — их можно подделать, поэтому проверяем.
	if msg == nil || msg.Chat.Type != models.ChatTypePrivate || msg.Chat.ID != cq.From.ID {
		h.answer(ctx, log, cq.ID, "")
		return
	}
	switch {
	case strings.HasPrefix(cq.Data, cityOK), strings.HasPrefix(cq.Data, cityNo):
		h.onCityCallback(ctx, log, cq)
		return
	case strings.HasPrefix(cq.Data, confirmPrefix):
		h.onConfirm(ctx, log, reqID, cq, strings.TrimPrefix(cq.Data, confirmPrefix))
		//add_reminder
		return
	case strings.HasPrefix(cq.Data, cancelPrefix):
		h.onCancel(ctx, log, cq, strings.TrimPrefix(cq.Data, cancelPrefix))
		return
	case !strings.HasPrefix(cq.Data, temperaturePrefix):
		h.answer(ctx, log, cq.ID, "")
		return
	}
	t, err := h.svc.SetTemperature(ctx, cq.From.ID, strings.TrimPrefix(cq.Data, temperaturePrefix))
	switch {
	case errors.Is(err, assistant.ErrInvalidTemperature):
		h.answer(ctx, log, cq.ID, textBadTemperature)
	case err != nil:
		log.Error("сохранение temperature", "error", err)
		h.answer(ctx, log, cq.ID, textInternalError)
	default:
		// answer убирает «часики» на кнопке и показывает всплывающую подсказку.
		h.answer(ctx, log, cq.ID, "Сохранено")
		h.reply(ctx, log, cq.From.ID, temperatureSetText(t), nil)
	}
}

// typing показывает «печатает…», пока не будет вызвана функция остановки.
func (h *Handler) typing(ctx context.Context, chatID int64) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done) // сообщаем, что горутина завершилась
		t := time.NewTicker(h.typingEvery)
		defer t.Stop()
		for {
			// Telegram показывает статус ~5 секунд, поэтому повторяем каждые 4.
			_ = h.send.SendTyping(ctx, chatID)
			select {
			case <-ctx.Done(): // ответ готов (вызвали stop) или вышел тайм-аут
				return
			case <-t.C: // прошло 4 секунды — отправляем статус снова
			}
		}
	}()
	// Функция остановки: отменить ctx и дождаться выхода горутины,
	// чтобы «печатает» не отправилось уже после ответа.
	return func() { cancel(); <-done }
}

// fail пишет ошибку в лог и отправляет пользователю короткое безопасное сообщение.
func (h *Handler) fail(ctx context.Context, log *slog.Logger, chatID int64, err error) {
	log.Error("ошибка обработки", "error", err)
	// Исходный контекст может быть уже отменён тайм-аутом — ответить всё равно нужно.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	h.reply(ctx, log, chatID, errorText(err), nil)
}

// reply отправляет одно сообщение. Возвращает false, если отправить не удалось.
func (h *Handler) reply(ctx context.Context, log *slog.Logger, chatID int64, text string, buttons [][]Button) bool {
	ctx, end := trace.Begin(ctx, "telegram", "send_message")
	if err := h.send.SendText(ctx, chatID, text, buttons); err != nil {
		end(trace.Span{Status: "failed", Code: "telegram_error"})
		log.Error("не удалось отправить сообщение", "error", err)
		return false
	}
	end(trace.Span{})
	return true
}

// answer отвечает на нажатие кнопки (обязательно, иначе кнопка «зависнет»).
func (h *Handler) answer(ctx context.Context, log *slog.Logger, id, text string) {
	if err := h.send.AnswerCallback(ctx, id, text); err != nil {
		log.Warn("не удалось ответить на callback", "error", err)
	}
}

// temperatureButtons — один ряд кнопок: [0.0] [0.3] [0.7] [1.0].
func temperatureButtons() [][]Button {
	row := make([]Button, 0, len(domain.AllowedTemperatures))
	for _, t := range domain.AllowedTemperatures {
		s := domain.FormatTemperature(t)
		row = append(row, Button{Text: s, Data: temperaturePrefix + s})
	}
	return [][]Button{row}
}

// parseCommand разбирает «/cmd@bot аргументы».
// "/settings@kairo_bot 0.3" → cmd="settings", args="0.3", ok=true.
func parseCommand(text string) (cmd, args string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	head, rest, _ := strings.Cut(text[1:], " ") // команда до первого пробела
	head, _, _ = strings.Cut(head, "@")         // убираем @имя_бота (так пишут в группах)
	return strings.ToLower(head), strings.TrimSpace(rest), head != ""
}

// newRequestID — 12 случайных hex-символов, например "584dfc7bd275".
func newRequestID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
