// Command httpserver is a small JSON API over multidb: one process, bearer tokens
// mapped to tenants, every route scoped by Row Level Security. Copy it and swap the
// Authenticator for your own token verifier.
//
// Environment:
//
//	MULTIDB_DSN        query-role DSN (multidb_app); use a transaction-mode pooler URL
//	MULTIDB_ADMIN_DSN  optional DDL DSN for Ensure (defaults to MULTIDB_DSN)
//	MULTIDB_SCHEMA     optional schema name (default "multidb")
//	MULTIDB_TOKENS     "token=tenant,token=tenant" for the StaticTokens authenticator
//	PORT               listen port (default 8080)
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hassaans/multidb"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tokens, err := ParseStaticTokens(os.Getenv("MULTIDB_TOKENS"))
	if err != nil {
		return fmt.Errorf("MULTIDB_TOKENS: %w", err)
	}
	opts := []multidb.Option{multidb.WithMaxConns(4)}
	if s := os.Getenv("MULTIDB_SCHEMA"); s != "" {
		opts = append(opts, multidb.WithSchema(s))
	}
	if a := os.Getenv("MULTIDB_ADMIN_DSN"); a != "" {
		opts = append(opts, multidb.WithAdminDSN(a))
	}
	store, err := multidb.Open(ctx, os.Getenv("MULTIDB_DSN"), opts...)
	if err != nil {
		return err
	}
	defer store.Close() // also writes the usage counted since the last flush
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := store.Ensure(ectx); err != nil {
		return err
	}

	addr := ":8080"
	if p := os.Getenv("PORT"); p != "" {
		addr = ":" + p
	}
	srv := &http.Server{Addr: addr, Handler: NewHandler(store, tokens), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("listening on %s", addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	sctx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	return srv.Shutdown(sctx)
}
