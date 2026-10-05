// Package health — служебная проверка состояния на 127.0.0.1:HEALTH_PORT/health.
//
// Ответ: {"status":"ok","database":"ok","polling":"running"} (HTTP 200)
// или "not_ready" с HTTP 503, если не отвечает БД или остановлен polling.
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// State — то, что проверяет /health. Заполняется в main.go.
type State struct {
	// Polling пишет main (true при запуске, false при остановке), а читает
	// HTTP-сервер в другой горутине — поэтому atomic, а не обычный bool.
	Polling atomic.Bool
	// Ping проверяет базу данных; ошибки драйвера наружу не возвращаются.
	Ping func(context.Context) error
}

// handle — обработчик GET /health.
func (s *State) handle(w http.ResponseWriter, r *http.Request) {
	dbOK := s.Ping != nil && s.Ping(r.Context()) == nil
	polling := s.Polling.Load()
	// Начинаем с «всё хорошо» и портим поля, которые не в порядке.
	body := map[string]string{"status": "ok", "database": "ok", "polling": "running"}
	code := http.StatusOK
	if !dbOK {
		body["database"] = "unavailable"
	}
	if !polling {
		body["polling"] = "stopped"
	}
	if !dbOK || !polling {
		body["status"] = "not_ready"
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// Serve запускает сервер только на loopback и останавливает его по ctx.
// Не блокирует: сервер работает в фоновой горутине.
func Serve(ctx context.Context, s *State, port int) error {
	// 127.0.0.1 — доступен только с этого компьютера (или изнутри контейнера), не из сети.
	// Listen делаем сразу, чтобы ошибку «порт занят» вернуть при запуске.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("health: порт %d занят или недоступен: %w", port, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handle)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	// Горутина остановки: ждёт отмены ctx (Ctrl+C) и аккуратно гасит сервер.
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	// Горутина сервера: принимает соединения, пока не вызван Shutdown.
	go srv.Serve(ln) //nolint:errcheck // после Shutdown всегда возвращает ErrServerClosed
	return nil
}

// Check — клиент для `bot healthcheck` (Docker HEALTHCHECK без curl в образе).
// Возвращает nil, только если /health ответил status=ok.
func Check(port int) error {
	// Proxy: nil — системный HTTP_PROXY не должен перехватывать запрос к localhost.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["status"] != "ok" {
		return fmt.Errorf("status=%q database=%q polling=%q", body["status"], body["database"], body["polling"])
	}
	return nil
}
