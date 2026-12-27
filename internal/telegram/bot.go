package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"itmo-tg-ai/internal/modes"
)

// pollTimeout — сколько Telegram держит запрос getUpdates открытым (long polling).
const pollTimeout = 30 * time.Second

// NewBot создаёт клиент Bot API. Все запросы, включая polling, идут через одну
// HTTP-сессию и, если задан, через прокси — без прямого обхода.
func NewBot(token, proxyURL string, log *slog.Logger, h *Handler) (*bot.Bot, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // не подхватываем системный HTTP_PROXY неявно
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("некорректный TELEGRAM_PROXY_URL")
		}
		transport.Proxy = http.ProxyURL(u)
	}
	// Тайм-аут HTTP чуть больше pollTimeout: иначе клиент оборвал бы long polling
	// раньше, чем Telegram успеет ответить пустым списком.
	client := &http.Client{Transport: transport, Timeout: pollTimeout + 10*time.Second}

	return bot.New(token,
		bot.WithHTTPClient(pollTimeout, client),
		bot.WithSkipGetMe(), // getMe вызывается явно с тайм-аутом в main
		// Получаем только нужные типы updates: сообщения и нажатия кнопок.
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		// Каждый update библиотека передаёт нашему обработчику (в отдельной горутине).
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, upd *models.Update) {
			h.Handle(ctx, upd)
		}),
		// Ошибки самой библиотеки (сеть, разбор) — в наш логгер, где маскируются секреты.
		// Иначе библиотека напечатала бы их через log.Printf, и URL с токеном попал бы в вывод.
		bot.WithErrorsHandler(func(err error) {
			msg := err.Error()
			// Ошибка разбора включает сырой update с текстом пользователя — его не пишем.
			if strings.HasPrefix(msg, "error decode update") {
				msg = "error decode update"
			}
			log.Warn("telegram", "error", msg)
		}),
	)
}

// BotSender реализует Sender поверх go-telegram/bot.
// Тонкая обёртка: переводит наши простые типы в параметры Bot API.
type BotSender struct{ B *bot.Bot }

// SendText — метод sendMessage. Текст уходит без parse_mode: модель не может
// вставить в ответ HTML/Markdown-разметку (например, ссылку-ловушку).
func (s BotSender) SendText(ctx context.Context, chatID int64, text string, buttons [][]Button) error {
	params := &bot.SendMessageParams{ChatID: chatID, Text: text} // без parse_mode
	if len(buttons) > 0 {
		// Наши Button → InlineKeyboardButton Telegram, с сохранением рядов.
		kb := make([][]models.InlineKeyboardButton, len(buttons))
		for i, row := range buttons {
			for _, b := range row {
				kb[i] = append(kb[i], models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
			}
		}
		params.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: kb}
	}
	_, err := s.B.SendMessage(ctx, params)
	return err
}

// SendFormatted — sendMessage с entities: Telegram сам выделит указанные фрагменты
// как код. Текст передаётся как есть, экранировать ничего не нужно.
func (s BotSender) SendFormatted(ctx context.Context, chatID int64, text string, entities []Entity) error {
	params := &bot.SendMessageParams{ChatID: chatID, Text: text}
	for _, e := range entities {
		params.Entities = append(params.Entities, models.MessageEntity{
			Type:     models.MessageEntityType(e.Type),
			Offset:   e.Offset,
			Length:   e.Length,
			Language: e.Language,
		})
	}
	_, err := s.B.SendMessage(ctx, params)
	return err
}

// SendTyping — метод sendChatAction: статус «печатает…» в шапке чата.
func (s BotSender) SendTyping(ctx context.Context, chatID int64) error {
	_, err := s.B.SendChatAction(ctx, &bot.SendChatActionParams{ChatID: chatID, Action: models.ChatActionTyping})
	return err
}

// AnswerCallback — метод answerCallbackQuery: подтверждает нажатие кнопки.
func (s BotSender) AnswerCallback(ctx context.Context, callbackID, text string) error {
	_, err := s.B.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: callbackID, Text: text})
	return err
}

// RegisterCommands публикует меню команд в клиенте Telegram.
// Список режимов берётся из modes.All(), поэтому новый режим попадёт в меню сам.
func RegisterCommands(ctx context.Context, b *bot.Bot) error {
	var cmds []models.BotCommand
	cmds = append(cmds, models.BotCommand{Command: "start", Description: "возможности и команды"})
	for _, m := range modes.All() {
		cmds = append(cmds, models.BotCommand{Command: m.ID, Description: m.Description})
	}
	cmds = append(cmds,
		models.BotCommand{Command: "settings", Description: "режим, модель и temperature"},
		models.BotCommand{Command: "reset", Description: "очистить историю диалога"},
		models.BotCommand{Command: "tools", Description: "инструменты агента (MCP)"},
		models.BotCommand{Command: "timezone", Description: "часовой пояс для напоминаний"},
		models.BotCommand{Command: "why", Description: "почему агент так решил"},
		models.BotCommand{Command: "city", Description: "выбрать город для сводки"},
		models.BotCommand{Command: "briefing_on", Description: "включить сводку в 08:00"},
		models.BotCommand{Command: "briefing_off", Description: "отключить сводку"},
		models.BotCommand{Command: "notifications", Description: "настройки уведомлений"},
		models.BotCommand{Command: "trace", Description: "просмотреть трассу запроса"},
	)
	_, err := b.SetMyCommands(ctx, &bot.SetMyCommandsParams{Commands: cmds})
	return err
}
