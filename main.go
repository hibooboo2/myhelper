// Command myhelper exposes a single-tool MCP server over Streamable HTTP.
// Clients connect with only the server URL.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const defaultAddr = "127.0.0.1:8765"

func main() {
	addr := flag.String("addr", envOr("MYHELPER_ADDR", defaultAddr), "HTTP listen address")
	flag.Parse()

	ask, err := newAsker()
	if err != nil {
		log.Fatalf("myhelper: %v", err)
	}

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           newHTTPHandler(newMCPServer(ask)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("myhelper: shutdown: %v", err)
		}
	}()

	log.Printf("myhelper MCP server listening at http://%s/mcp (root URL http://%s/ also works)", *addr, *addr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("myhelper: %v", err)
	}
	<-shutdownDone
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
