// Command tomato runs the platform. Usage: tomato [all|gateway|control|worker|mock|loadtest]
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tomato/internal/app"
	"tomato/internal/core"
	"tomato/internal/loadtest"
	"tomato/internal/mockllm"
)

func main() {
	role := app.All
	if len(os.Args) > 1 {
		role = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	port := core.Env("PORT", "8080")

	var handler http.Handler
	closeApp := func() {}
	switch role {
	case "loadtest":
		if err := loadtest.Run(ctx, os.Args[2:]); err != nil {
			slog.Error("loadtest", "err", err)
			os.Exit(1)
		}
		return
	case "mock":
		m := mockllm.New()
		m.Delay = time.Duration(core.EnvInt("MOCK_DELAY_MS", 100)) * time.Millisecond
		m.ChunkDelay = time.Duration(core.EnvInt("MOCK_CHUNK_MS", 10)) * time.Millisecond
		handler = m
	case app.All, app.Gateway, app.Control, app.Worker:
		a, err := app.Build(ctx, role, "http://127.0.0.1:"+port)
		if err != nil {
			slog.Error("startup failed", "err", err)
			os.Exit(1)
		}
		a.Start(ctx)
		handler, closeApp = a.Handler, a.Close
	default:
		slog.Error("unknown role", "role", role)
		os.Exit(2)
	}

	srv := &http.Server{Addr: ":" + port, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	slog.Info("listening", "port", port, "role", role)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
	closeApp()
}
