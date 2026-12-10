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
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5/pgxpool"
)

type service struct {
	db      *pgxpool.Pool
	auth    authentication
	routes  map[string]procedure
	clock   func() time.Time
	origins []string
}

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value >= 0 {
		return value
	}
	return fallback
}

func pool(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid DATABASE_URL")
	}
	// Prisma's schema option is a search path, not a PostgreSQL startup parameter.
	if schema, ok := cfg.ConnConfig.RuntimeParams["schema"]; ok {
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		delete(cfg.ConnConfig.RuntimeParams, "schema")
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.MaxConns = int32(envInt("DATABASE_POOL_SIZE", 10))
	cfg.MinConns = int32(envInt("DATABASE_MIN_CONNECTIONS", 0))
	cfg.MaxConnIdleTime = time.Duration(envInt("DATABASE_IDLE_TIMEOUT_MS", 30000)) * time.Millisecond
	cfg.ConnConfig.ConnectTimeout = time.Duration(envInt("DATABASE_CONNECTION_TIMEOUT_MS", 5000)) * time.Millisecond
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err = db.Ping(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func run(ctx context.Context) error {
	db, err := pool(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	s := &service{db: db, clock: time.Now, origins: strings.Split(os.Getenv("CORS_ORIGINS"), ",")}
	if len(os.Args) > 1 {
		if os.Args[1] != "import-historical" {
			return errors.New("unknown subcommand")
		}
		return s.importCSV(ctx, os.Args[2:])
	}
	if fixed := os.Getenv("BCV_TEST_NOW"); os.Getenv("NODE_ENV") == "test" && fixed != "" {
		instant, err := time.Parse(time.RFC3339Nano, fixed)
		if err != nil {
			return err
		}
		s.clock = func() time.Time { return instant }
	}
	s.routes = map[string]procedure{
		"exchangeRates.getByDate":    {http.MethodGet, public, dateInput, s.byDate},
		"exchangeRates.getLatest":    {http.MethodGet, public, noInput, s.latest},
		"historicalRates.getHistory": {http.MethodGet, userOrServer, historyInput, s.history},
		"customRates.list":           {http.MethodGet, userOnly, noInput, s.customList},
		"customRates.create":         {http.MethodPost, userOnly, createInput, s.customCreate},
		"customRates.update":         {http.MethodPost, userOnly, updateInput, s.customUpdate},
		"customRates.delete":         {http.MethodPost, userOnly, deleteInput, s.customDelete},
		"account.delete":             {http.MethodPost, userOnly, noInput, s.deleteAccount},
	}
	host := "127.0.0.1"
	if os.Getenv("NODE_ENV") == "development" {
		host = "0.0.0.0"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "3007"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	stopIngestion, err := s.startIngestion(ctx)
	if err != nil {
		listener.Close()
		return err
	}
	defer stopIngestion()
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Serve(listener) }()
	log.Printf("BCV API listening on %s", listener.Addr())
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		return srv.Shutdown(drain)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
