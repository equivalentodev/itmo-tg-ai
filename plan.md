# План ЛР2

Связывает требования методички с этапами и тестами. `[x]` — выполнено.
Отклонения от первоначального решения записываются в конце.

## Этап 0. Подготовка
- [x] ЛР1 зафиксирована тегом `lab1`.
- [x] `AGENTS.md`, `spec.md`, `plan.md` до начала кода.
- [x] Выбрать MCP SDK: официальный Go SDK `modelcontextprotocol/go-sdk` v1.6.0.
- [x] Выбрать погодный сервис: Open-Meteo (без ключа, есть геокодер со страной и регионом).
- [x] Обезличенное расписание на семестр: `data/schedule.json`.

## Этап 1. Общие типы и время
- [x] `internal/timeutil`: проверка IANA-зоны, разрешение локального времени
  (несуществующее / неоднозначное при переходе на летнее время), неделя пн–вс.
  Тесты: неизвестная зона, переходы DST (Europe/Berlin), граница месяца и года.
- [x] `time/tzdata` встроен в бинарники — одинаковое поведение на Linux, macOS, Windows.

## Этап 2. MCP-сервер (`internal/mcpserver`, `cmd/mcp-server`)
- [x] `get_weather`: геокодирование, неоднозначность, тайм-аут, 5xx, некорректный JSON.
  Тесты 1–3 на `httptest`.
- [x] `get_schedule`: дата ISO, пустой список, неверный формат. Тесты 4–6.
- [x] `add_reminder`: доверенный владелец из `_meta` (HMAC), будущее время,
  длины, идемпотентность по `action_key`. Тесты 7–9 (PostgreSQL).
- [x] Ресурс `schedule://current-week`. Тест 12.
- [x] `outputSchema` у всех инструментов, `structuredContent`.
- [x] Проверка независимым клиентом: тест обнаружения через `InMemoryTransport`,
  инструкция для MCP Inspector в README.

## Этап 3. MCP-клиент (`internal/mcpclient`)
- [x] Запуск сервера через `CommandTransport`, `initialize`, `tools/list`.
- [x] Разрешены только обнаруженные инструменты; проверка аргументов по `inputSchema`
  и результата по `outputSchema` (`google/jsonschema-go`).
- [x] Переподключение при разрыве, понятная ошибка при недоступности.

## Этап 4. Агентный цикл (`internal/assistant`)
- [x] `llm`: нативный tool calling (`tools`, `tool_calls`, сообщения `tool`).
- [x] Цикл: ≤ 2 MCP-вызовов, ≤ 3 обращений к модели, `ask_clarification`.
- [x] Семантическая проверка аргументов, результат инструмента — данные.
- [x] Подготовка напоминания, подтверждение, выполнение по кнопке.
- [x] Аудит каждого запроса.
- Тесты: 13, 14, лимит вызовов, инъекция в данных, MCP недоступен.

## Этап 5. Хранилище (миграция `002_lab2.sql`)
- [x] `user_settings.timezone`, `pending_actions`, `reminders`, `agent_audit`.
- [x] Атомарный захват подтверждения, `UNIQUE (chat_id, source_update_id)`.
- Тесты 10, 11 — интеграционные на PostgreSQL.

## Этап 6. Telegram
- [x] `/tools`, `/timezone`, `/why`, `/start` и меню команд.
- [x] Кнопки «Подтвердить»/«Отменить», проверка владельца callback.

## Этап 7. Эксперимент и документация
- [x] `cmd/routing`: прогон `docs/evaluation/lab2-routing.json`, таблица и метрики.
- [x] Полный прогон на модели из `.env`, анализ ошибки и повтор `weather_1`
  после уточнения описания поля `city`. Результаты — в отчёте ЛР2.
- [x] README: запуск, MCP Inspector, таблица тестов.
- [ ] Тег `lab2` после прогона эксперимента и проверки вживую.

## Соответствие обязательных тестов

| № | Сценарий | Тест |
|---|---|---|
| 1 | Погода для существующего города | `mcpserver.TestWeatherOK` |
| 2 | Город не найден | `mcpserver.TestWeatherCityNotFound` |
| 3 | Тайм-аут или некорректный ответ | `mcpserver.TestWeatherTimeoutAndBadResponse` |
| 4 | Занятия найдены | `mcpserver.TestScheduleFound` |
| 5 | Занятий нет | `mcpserver.TestScheduleEmpty` |
| 6 | Неверный формат даты | `mcpserver.TestScheduleBadDate` |
| 7 | Напоминание после подтверждения | `assistant.TestConfirmCreatesReminder`, `mcpserver.TestIntegrationAddReminder` |
| 8 | Прошедшее время / пустой текст | `assistant.TestReminderPastOrEmptyRejected`, `mcpserver.TestAddReminderValidation` |
| 9 | Тот же ключ — одна запись | `mcpserver.TestIntegrationAddReminder` |
| 10 | Повтор update и конкурентное подтверждение | `assistant.TestIntegrationDuplicateUpdateAndConcurrentConfirm` |
| 11 | Чужое действие недоступно | `assistant.TestOtherUserCannotConfirmOrCancel`, `storage.TestIntegrationPendingIsolation` |
| 12 | Неделя на границе месяца/года | `timeutil.TestWeekBounds`, `mcpserver.TestCurrentWeekResource` |
| 13 | Неизвестная зона / время без зоны | `timeutil.TestLoadZone`, `assistant.TestReminderWithoutTimezoneIsRejected` |
| 14 | Неизвестный инструмент / лишние аргументы | `assistant.TestUnknownToolRejected`, `mcpclient.TestExtraArgumentsRejected` |

Негативные сценарии: `assistant.TestNegative*` (см. README, раздел 8).

## Отклонения
- Методичка ориентирована на Python (Pydantic, pytest); проект на Go, поэтому
  структурированный выбор — нативный tool calling, проверка — JSON Schema из MCP.
- Уточнение оформлено локальным инструментом `ask_clarification`, а не свободным
  текстом: так действие `clarify` машинно проверяемо в `/why` и в эксперименте.

## ЛР3

- [x] Router и Supervisor с проверяемым JSON-решением, тремя специализациями
  и совместимостью с прежними режимами.
- [x] Политика по инструментам и ресурсам, встроенный учебный корпус и MCP-каталог.
- [x] Подтверждение города и управление согласием на ежедневную сводку.
- [x] Очередь PostgreSQL, отправка напоминаний и сводок, аренда задания и повторы.
- [x] Трассы маршрутизации, модели, MCP и доставки. Команда `/trace`.
- [x] Тесты полномочий, шести сценариев безопасности и очереди PostgreSQL.
- [ ] Завершить официальный прогон после сброса квоты OpenRouter. Получено
  пять правильных решений, десять строк ждут ответа API. Состояние прогона
  сохранено и связано с [отчётом ЛР3](docs/lab3-report.md).
- [ ] Живая проверка Telegram перед фиксацией сдаваемой версии тегом `lab3`.
