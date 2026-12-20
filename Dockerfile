FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bot ./cmd/bot && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mcp-server ./cmd/mcp-server

# distroless: без shell и пакетного менеджера, запуск от непривилегированного пользователя.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bot /bot
# MCP-сервер запускается ботом как дочерний процесс (stdio).
COPY --from=build /out/mcp-server /mcp-server
# Обезличенное расписание — источник get_schedule (SCHEDULE_FILE).
COPY data/schedule.json /data/schedule.json
ENTRYPOINT ["/bot", "-env-file", ""]
