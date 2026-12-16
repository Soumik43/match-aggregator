package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/soumik43/match-aggregator/internal/poller"
	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	dbPath := flag.String("db", "aggregator.db", "SQLite database file")
	primary := flag.String("primary", "provider-a", "provider that serves the match whenever it has data")
	providerB := flag.String("provider-b-url", "http://localhost:8081", "Provider B base URL; empty disables polling")
	pollEvery := flag.Duration("poll-interval", 2*time.Second, "how often to poll Provider B")
	flag.Parse()
	if !server.KnownProvider(*primary) {
		log.Fatalf("-primary must be provider-a or provider-b, got %q", *primary)
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var polling sync.WaitGroup
	if *providerB != "" {
		p := poller.New(st, *providerB, log.Printf)
		polling.Go(func() { p.Run(ctx, *pollEvery) })
		log.Printf("polling %s every %s", *providerB, *pollEvery)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.New(st, *primary),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("aggregator listening on %s", *addr)

	select {
	case err := <-errc:
		log.Fatal(err)
	case <-ctx.Done():
	}

	log.Print("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	polling.Wait()
}
