package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/server"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	settings, err := config.Load()
	if err != nil {
		log.Fatalf("load settings: %v", err)
	}
	app := server.New(settings, server.Options{})
	app.Startup()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go app.RunReconcile(ctx)

	port := os.Getenv("BROWSER_PORT")
	if port == "" {
		port = "8000"
	} else if _, err := strconv.Atoi(port); err != nil {
		log.Printf("invalid BROWSER_PORT %q; using 8000", port)
		port = "8000"
	}
	httpServer := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	log.Printf("Docker Browser controller listening on :%s", port)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
