// Command chessrepeat-tool-call serves Stockfish over HTTP so a language model
// can call it as a tool.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jacokyle01/chessrepeat-tool-call/internal/engine"
	"github.com/jacokyle01/chessrepeat-tool-call/internal/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	opts := engine.Options{
		Path:          env("STOCKFISH_PATH", "stockfish"),
		Instances:     envInt("ENGINE_INSTANCES", 2),
		Threads:       envInt("ENGINE_THREADS", 1),
		HashMB:        envInt("ENGINE_HASH_MB", 128),
		DefaultDepth:  envInt("DEFAULT_DEPTH", 18),
		MaxDepth:      envInt("MAX_DEPTH", 30),
		MaxMultiPV:    envInt("MAX_MULTIPV", 5),
		SearchTimeout: envDur("SEARCH_TIMEOUT", 30*time.Second),
	}

	analyzer, err := engine.New(opts)
	if err != nil {
		return err
	}
	defer analyzer.Close()

	addr := env("ADDR", ":8081")
	// The HTTP deadline sits above the engine's own so a slow search reports
	// "search timed out" rather than the connection simply dropping.
	srv := server.New(analyzer, env("API_KEY", ""), opts.SearchTimeout*2+5*time.Second, log)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      opts.SearchTimeout*3 + 10*time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Info("serving stockfish",
		"addr", addr,
		"engine", analyzer.Name(),
		"instances", opts.Instances,
		"threads_each", opts.Threads,
		"default_depth", opts.DefaultDepth,
		"auth", env("API_KEY", "") != "",
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(env(k, "")); err == nil {
		return v
	}
	return def
}
