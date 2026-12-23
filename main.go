// Command myhelper exposes a single-tool MCP server over Streamable HTTP.
// Clients connect with only the server URL.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const defaultAddr = "127.0.0.1:8765"

var shutdownSignals = []os.Signal{
	os.Interrupt,
	syscall.SIGTERM,
	syscall.SIGHUP,
	syscall.SIGQUIT,
}

func main() {
	addr := flag.String("addr", envOr("MYHELPER_ADDR", defaultAddr), "HTTP listen address")
	configPath := flag.String("config", envOr("MYHELPER_CONFIG", defaultConfigPath()), "path to the JSON database config")
	flag.Parse()

	// Cancel active request contexts and database queries on the first signal.
	// A second signal exits at once because stop restores default handling.
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals...)
	defer stop()

	if info, err := os.Stat(*configPath); err == nil && info.Mode().Perm()&0o077 != 0 {
		log.Printf("myhelper: warning: config %s is accessible by other users; set mode 0600", *configPath)
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("myhelper: %v", err)
	}
	exec, err := newDBExecutor(cfg)
	if err != nil {
		log.Fatalf("myhelper: %v", err)
	}
	exec.baseCtx = ctx

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("myhelper: listen on %s: %v", *addr, err)
	}

	httpServer := &http.Server{
		Handler:           newHTTPHandler(newMCPServer(exec)),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      900 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- httpServer.Serve(listener)
	}()

	log.Printf(
		"myhelper MCP server listening at http://%s/mcp (root URL http://%s/ also works; default database connection: %s)",
		listener.Addr(), listener.Addr(), cfg.DefaultConnection,
	)
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("myhelper: %v", err)
		}
	case <-ctx.Done():
		// Restore the default signal behavior so a second signal exits at once.
		stop()
		log.Printf("myhelper: shutdown signal received; stopping server")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("myhelper: graceful shutdown: %v; closing active connections", err)
			if closeErr := httpServer.Close(); closeErr != nil {
				log.Printf("myhelper: close active connections: %v", closeErr)
			}
		}
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("myhelper: serve: %v", err)
		}
		log.Printf("myhelper: stopped")
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
