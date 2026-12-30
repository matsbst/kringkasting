// Command kringkasting serves NRK podcasts as open RSS feeds.
//
//	kringkasting              run the server
//	kringkasting healthcheck  exit 0 when the local server answers (Docker HEALTHCHECK)
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/matsbst/kringkasting/internal/app"
	"github.com/matsbst/kringkasting/internal/config"
)

const (
	// httpShutdownGrace and closeShutdownGrace run sequentially on SIGTERM
	// (20 s worst case), matching compose.yaml's stop_grace_period: 25s so
	// 5 s of headroom remains for counter flushing and SQLite WAL checkpointing
	// before SIGKILL.
	httpShutdownGrace  = 10 * time.Second
	closeShutdownGrace = 10 * time.Second
)

func main() {
	cfg := config.FromEnv()
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(cfg))
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func healthcheck(cfg config.Config) int {
	_, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		port = "8000"
	}
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/personvern")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "status", resp.StatusCode)
		return 1
	}
	return 0
}

func run(cfg config.Config) error {
	// background work belongs to the process, never to a request
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.Origin == "" {
		log.Print("APP_ORIGIN is not set: feed and page URLs follow each request's Host header. Set it to your public URL.")
	}
	application, err := app.New(ctx, cfg, app.Options{})
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           application.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// a client that stops reading can't hold a connection forever;
		// generous, as a cold feed waits for NRK and full archives are large
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		log.Printf("Kringkasting listening on %s", cfg.Addr)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Print("Shutting down")
	}
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownGrace)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
	// ctx is cancelled, so background workers stop once Close cancels
	// in-flight NRK calls; then counters flush and the database closes.
	// Its own grace period, so a slow HTTP shutdown can't leave cleanup no
	// time at all.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), closeShutdownGrace)
	defer cancelClose()
	return application.Close(closeCtx)
}
