package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"fareweave/internal/httpapi"
	"fareweave/internal/ledger"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP listen address")
	file := flag.String("ledger", "var/ledger.json", "local ledger file")
	first := flag.String("first-cycle", "2026-01", "first clearing cycle, YYYY-MM")
	flag.Parse()

	store, err := ledger.Open(*file, *first)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Addr: *addr, Handler: httpapi.New(store, time.Now),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: time.Minute,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	go func() {
		<-ctx.Done()
		shutdown, release := context.WithTimeout(context.Background(), 10*time.Second)
		defer release()
		if err := server.Shutdown(shutdown); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("FareWeave listening on %s", *addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
