# Где MCP находится в коде

> **MCP (Model Context Protocol)** — протокол, по которому бот подключается к серверу инструментов, узнаёт их имена и схемы через `tools/list`, вызывает инструмент через `tools/call` и получает структурированный результат.

Открывай файлы в порядке ниже. Ссылки ведут к конкретным строкам исходников.

## 1. Где запускается сервер

**[Makefile, строка 20](../Makefile#L20)** — команда `make run` поднимает базу, собирает сервер и запускает бота.

```makefile
run: db mcp-server
	go run ./cmd/bot

mcp-server:
	go build -o bin/mcp-server ./cmd/mcp-server
```

**[cmd/bot/main.go, строка 139](../cmd/bot/main.go#L139)** — бот создаёт MCP-клиент, вызывает `tools.Connect(ctx)` и подключает его к агенту через `svc.EnableAgent(...)`.

```go
tools := mcpclient.New(mcpclient.CommandDialer(cfg.MCPServerCommand, serverEnv, os.Stderr), log)
```

**[internal/mcpclient/client.go, строка 59](../internal/mcpclient/client.go#L59)** — `CommandDialer` готовит запуск отдельного процесса через `exec.Command` и возвращает `mcp.CommandTransport`.

**[cmd/mcp-server/main.go, строка 87](../cmd/mcp-server/main.go#L87)** — с этой строки сервер слушает MCP-запросы через стандартный ввод и пишет ответы в стандартный вывод. Журнал идёт в `stderr`.

```go
return srv.Run(ctx, &mcp.StdioTransport{})
```

## 2. Где бот узнаёт, какие инструменты есть

**[internal/mcpclient/client.go, строка 123](../internal/mcpclient/client.go#L123)** — `client.Connect(ctx, t, nil)` устанавливает MCP-сессию и выполняет `initialize`. На [строке 132](../internal/mcpclient/client.go#L132) `session.Tools(ctx, nil)` читает `tools/list`. Клиент сохраняет описания и проверяемые схемы инструментов.

**[internal/mcpserver/server.go, строка 169](../internal/mcpserver/server.go#L169)** — сервер регистрирует инструменты через `mcp.AddTool`. Здесь видно, какой обработчик относится к каждой MCP-команде.

| Имя | Где находится обработчик |
|---|---|
| `get_weather` | [handlers.weather](../internal/mcpserver/server.go#L231) → [поиск города и запрос погоды](../internal/mcpserver/weather.go#L66) |
| `get_schedule` | [handlers.schedule](../internal/mcpserver/server.go#L259) → [поиск занятий по дате](../internal/mcpserver/schedule.go#L75) |
| `add_reminder` | [handlers.addReminder](../internal/mcpserver/server.go#L267) → [запись в PostgreSQL](../internal/storage/reminders.go#L29) |
| `schedule://current-week` | [handlers.week](../internal/mcpserver/server.go#L320). Это ресурс, доступный через `resources/read`. |

Описание параметра `city`, которое менялось для эксперимента v2, находится в [структуре weatherIn, строка 78](../internal/mcpserver/server.go#L78). Модель получает это описание в схеме из `tools/list`.

## 3. Где бот вызывает инструмент и получает результат

| Что искать в коде | Где открыть |
|---|---|
| Telegram передаёт обычный текст агенту | [internal/telegram/handler.go, onText](../internal/telegram/handler.go#L178) |
| Агент добавляет обнаруженные инструменты и вызывает модель | [internal/assistant/agent.go, runAgent](../internal/assistant/agent.go#L243) |
| Схемы попадают в поле `tools` HTTP-запроса к OpenRouter | [internal/llm/client.go, once](../internal/llm/client.go#L246) |
| Валидируется предложенный моделью аргумент, включая календарную дату расписания | [internal/assistant/agent.go, validateReadArgs](../internal/assistant/agent.go#L389) |
| Агент вызывает инструмент чтения | [internal/assistant/agent.go, строка 368](../internal/assistant/agent.go#L368) |
| Клиент отправляет реальный `tools/call` по MCP | [internal/mcpclient/client.go, строка 276](../internal/mcpclient/client.go#L276) |
| Клиент проверяет `structuredContent` | [internal/mcpclient/client.go, строка 289](../internal/mcpclient/client.go#L289) |
| Агент добавляет результат в диалог с моделью как сообщение роли `tool` | [internal/assistant/agent.go, toolMessage](../internal/assistant/agent.go#L544) |

```go
// internal/assistant/agent.go:368
raw, err := a.tools.Call(ctx, call.Name, args, nil)

// internal/mcpclient/client.go:276
res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args, Meta: meta})
```

У модели в ответе приходит `tool_calls` — предложение вызвать функцию с аргументами. Фактический вызов MCP начинается на второй показанной строке.

## 4. Где подтверждается напоминание

1. [prepareReminder](../internal/assistant/agent.go#L421) проверяет текст, часовой пояс и время. Она сохраняет ожидающее действие и возвращает параметры для кнопок.
2. [onConfirm](../internal/telegram/agent.go#L67) получает нажатие кнопки и передаёт идентификатор пользователя и действия.
3. [ClaimPending](../internal/storage/agent.go#L95) атомарно проверяет владельца, срок и статус `pending`, затем выставляет `executing`.
4. [ConfirmReminder](../internal/assistant/agent.go#L150) подписывает данные владельца и на [строке 176](../internal/assistant/agent.go#L176) вызывает MCP с токеном в `_meta`.
5. [owner](../internal/mcpserver/server.go#L307) проверяет подпись. [AddReminder](../internal/storage/reminders.go#L29) пишет строку в базу. Уникальный `action_key` защищает от дубликатов.

## 5. Команды для проверки

| Команда | Где объявлена | Что проверяет |
|---|---|---|
| `make run` | [Makefile:20](../Makefile#L20) | Полный запуск бота и MCP-сервера |
| `make mcp-server` | [Makefile:23](../Makefile#L23) | Сборку `bin/mcp-server` |
| `make inspector` | [Makefile:29](../Makefile#L29) | Инструменты и ресурс через отдельный клиент. Нужен Node.js |
| `make test-integration` | [Makefile:40](../Makefile#L40) | Повторы и конкурентное подтверждение на PostgreSQL |
| `make routing` | [Makefile:59](../Makefile#L59) | Выбор инструмента и аргументов моделью |

В Telegram отправь `/tools`, затем «Какие пары 12 октября 2026?» и `/why`. Обработчики команд [onTools и onWhy](../internal/telegram/agent.go#L18) показывают соответственно список, полученный от MCP, и последнюю запись аудита агента.

## 6. Полный пайплайн

### 6.1. От запуска до готовности принимать сообщения

```text
make run
  ├─ Docker Compose запускает PostgreSQL
  ├─ Go собирает cmd/mcp-server в bin/mcp-server
  └─ запускается cmd/bot
       ├─ подключается к PostgreSQL и применяет миграции
       ├─ создаёт клиента OpenRouter и сервис ассистента
       ├─ запускает bin/mcp-server дочерним процессом
       │    ├─ сервер загружает расписание и готовит хранилище
       │    └─ сервер начинает принимать запросы через stdio
       ├─ MCP-клиент выполняет initialize → tools/list
       └─ бот начинает получать сообщения Telegram через polling
```

Сборка создаёт исполняемый файл. Его запускает уже сам бот через `CommandDialer`. При штатном запуске MCP-сервер получает нужные настройки из окружения дочернего процесса. Если первичное подключение к MCP не удалось, бот записывает ошибку и продолжает запуск Telegram. [Makefile](../Makefile#L20) · [Запуск бота](../cmd/bot/main.go#L90) · [Запуск MCP-сервера](../cmd/mcp-server/main.go#L47)

У бота отдельные каналы связи: Telegram Bot API для сообщений, HTTP Chat Completions для модели в OpenRouter и `stdio` для локального MCP-сервера. MCP-клиент пишет запросы в `stdin` сервера и читает ответы из его `stdout`. [Транспорт MCP](../internal/mcpclient/client.go#L59) · [HTTP-клиент модели](../internal/llm/client.go#L246)

### 6.2. От сообщения Telegram до решения агента

1. **Telegram → `Handler.Handle`.** Обычный текст идёт через `onMessage` и `onText` в `AskUpdate`. Команды вроде `/tools`, `/timezone` и `/why` обрабатываются отдельной веткой. Нажатие кнопки приходит отдельным событием. [Telegram-обработчик](../internal/telegram/handler.go#L66)
2. **`AskUpdate` → `runAgent`.** Агент получает настройки, историю, часовую зону и обнаруженные инструменты. `chatID` связывает запрос с пользователем, `updateID` идентифицирует событие Telegram, `requestID` связывает записи в диагностике. [Агент](../internal/assistant/agent.go#L224)
3. **Агент → OpenRouter.** В запрос попадают инструкция режима, правила агента, история и вопрос. Описания и схемы из MCP передаются в поле `tools`. Дополнительно бот добавляет локальный `ask_clarification`. [Сборка запроса](../internal/assistant/agent.go#L263) · [Отправка модели](../internal/llm/client.go#L246)
4. **OpenRouter → агент.** Модель возвращает готовый текст или `tool_calls` с предложенным именем инструмента и аргументами. Агент проверяет, доступен ли предложенный инструмент, и выбирает ветку обработки. [Разбор ответа модели](../internal/assistant/agent.go#L294)

| Что предлагает модель | Что делает бот |
|---|---|
| Готовый ответ без инструмента | Возвращает текст в Telegram. |
| `ask_clarification` | Показывает уточняющий вопрос, например «Во сколько вечером?». Это локальная ветка бота. |
| `get_schedule` или `get_weather` | Проверяет аргументы и вызывает MCP-инструмент чтения. |
| `add_reminder` | Проверяет параметры и показывает кнопки подтверждения. |
| Неизвестный инструмент | Отклоняет вызов. В зависимости от ситуации передаёт ошибку модели или сообщает пользователю о недоступности инструментов. |

### 6.3. Полный цикл чтения через MCP

На примере сообщения **«Какие пары 12 октября 2026?»**:

```text
Пользователь → Telegram → onText → AskUpdate → runAgent
  → OpenRouter получает вопрос и схемы
  ← tool_calls: get_schedule, {"date":"2026-10-12"}
  → validateReadArgs проверяет схему и календарную дату
  → a.tools.Call → session.CallTool → tools/call по stdio
  → handlers.schedule → Schedule.Lessons
  ← structuredContent со списком занятий
  → OpenRouter получает сообщение роли tool
  ← итоговый текст с расписанием
  → Telegram отправляет ответ пользователю
```

`validateReadArgs` отклоняет невозможную дату вроде `2026-02-30` до отправки `tools/call`. После вызова MCP-клиент проверяет `structuredContent` и выходную схему, если она объявлена. `toolMessage` передаёт данные модели с источником и `tool_call_id`, который связывает результат с предложением модели. `finish` сохраняет вопрос и итоговый ответ, а `audit` сохраняет результат обработки для `/why`. [Проверка даты](../internal/assistant/agent.go#L389) · [MCP-вызов](../internal/mcpclient/client.go#L265) · [Результат для модели](../internal/assistant/agent.go#L544) · [История и аудит](../internal/assistant/agent.go#L409)

Для **погоды** путь до MCP такой же. Дальше `handlers.weather` вызывает `FindPlaces`, который обращается к геокодеру Open-Meteo. Если место определено, `Current` запрашивает погоду по координатам. Фактический HTTP-запрос выполняет `getOnce`. При нескольких одинаковых названиях сервер возвращает кандидатов, а агент предлагает уточнить страну или регион. [Погодный обработчик](../internal/mcpserver/server.go#L231) · [Геокодирование](../internal/mcpserver/weather.go#L66) · [Текущая погода](../internal/mcpserver/weather.go#L127) · [HTTP-запрос](../internal/mcpserver/weather.go#L183)

Ресурс **`schedule://current-week`** проходит отдельным путём: MCP-клиент обнаруживает его через `resources/list` и читает через `resources/read`. Обработчик `week` возвращает семь дней расписания. В штатном запросе к OpenRouter бот передаёт список инструментов из `tools/list`. [Обработчик ресурса](../internal/mcpserver/server.go#L320)

### 6.4. Полный цикл записи напоминания

```text
«Напомни завтра в 18:30 отправить отчёт»
  → модель предлагает add_reminder
  → prepareReminder проверяет текст, часовой пояс и время
  → CreatePending сохраняет действие в pending_actions
  → Telegram показывает «Подтвердить» и «Отменить»

Пользователь нажимает «Подтвердить»
  → onConfirm получает callback из Telegram
  → ConfirmReminder → ClaimPending: pending → executing
  → trust.Sign подписывает данные владельца и действия
  → tools/call: text и remind_at в arguments, токен в _meta
  → MCP-сервер проверяет подпись и срок токена
  → AddReminder записывает напоминание в PostgreSQL
  ← номер напоминания
  → CompletePending: executing → done
  → Telegram показывает номер пользователю
```

Кнопка действует пять минут. После её нажатия бот создаёт подписанный токен со сроком две минуты. При нажатии «Отменить» хранилище переводит ожидающее действие в `cancelled`. При повторном подтверждении защиту дают атомарная смена статуса и уникальный `action_key` напоминания. [Подготовка](../internal/assistant/agent.go#L421) · [Подтверждение](../internal/assistant/agent.go#L150) · [Проверка владельца](../internal/mcpserver/server.go#L307) · [Запись](../internal/storage/reminders.go#L29)

### 6.5. Что видно в Telegram

- **`/tools`** — инструменты, обнаруженные через MCP. Локальный `ask_clarification` в этом списке отсутствует.
- **`/why` после обычного вопроса** — «ответ без инструмента».
- **`/why` после запроса расписания** — `get_schedule`, статус проверки аргументов и выполнения.
- **`/why` после подготовки напоминания** — действие ожидает подтверждения. Нажатие «Подтвердить» создаёт отдельную запись аудита с результатом вызова.

Команда `/why` читает последнюю запись агента для текущего чата через `LastDecision → LastAudit`. [Команды Telegram](../internal/telegram/agent.go#L18) · [Чтение аудита](../internal/storage/agent.go#L185)

## 7. Цикл на примере команды `/tools`

Ты отправляешь **`/tools`** в личном чате с ботом и получаешь список из трёх MCP-инструментов. Вот путь одного сообщения:

```text
Telegram присылает update с текстом "/tools"
  → Handler.Handle → onMessage
  → parseCommand выделяет имя "tools"
  → onCommand → onTools
  → assistant.Service.ToolList
  → mcpclient.Client.Tools → ensure
  ← список инструментов текущей MCP-сессии
  → toolsText собирает ответ
  → h.reply отправляет список в Telegram
```

### Шаг 1. Бот распознаёт команду

`onMessage` передаёт текст в `parseCommand`. Когда разбор успешен, обработчик вызывает `onCommand` и выходит через `return`. Ветка обычного текста `onText` в этом случае пропускается. Внутри `onCommand` выбирается этот блок. [Вход сообщения](../internal/telegram/handler.go#L86) · [Ветка команды](../internal/telegram/handler.go#L142)

```go
case "tools":
	h.onTools(ctx, log, chatID)
```

### Шаг 2. Бот берёт список у MCP-клиента

`onTools` вызывает `h.svc.ToolList(ctx)`, а сервис обращается к `s.agent.tools.Tools(ctx)`. В MCP-клиенте `ensure` проверяет, есть ли сохранённая сессия. При обычном запуске её уже создал `tools.Connect`, а `tools/list` уже заполнил карту инструментов. `Tools` возвращает элементы этой карты, отсортированные по имени. Если сессия сброшена после разрыва, `ensure` может заново подключиться и повторить обнаружение. [onTools](../internal/telegram/agent.go#L18) · [ToolList](../internal/assistant/agent.go#L101) · [ensure](../internal/mcpclient/client.go#L192) · [Tools](../internal/mcpclient/client.go#L219)

### Шаг 3. Бот отправляет ответ в Telegram

`toolsText` переводит признак `ReadOnly` в подпись для пользователя. Для `get_schedule` и `get_weather` это «чтение», для `add_reminder` — «изменение, нужно подтверждение». Затем `onTools` отправляет текст через `h.reply`. При ошибке получения инструментов обработчик сообщает об их недоступности. [Формат списка](../internal/telegram/texts.go#L106) · [Отправка ответа](../internal/telegram/agent.go#L18)

У `/tools` нет шага с OpenRouter: команда показывает уже обнаруженные возможности. Чтобы увидеть **вызов конкретного инструмента** через `tools/call`, следом отправь «Какие пары 12 октября 2026?». Этот путь разобран в [разделе 6.3](#63-полный-цикл-чтения-через-mcp).
