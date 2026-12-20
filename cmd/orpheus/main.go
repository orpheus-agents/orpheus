package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/orpheus-agents/orpheus/internal/agentbox"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/diagnostic"
	"github.com/orpheus-agents/orpheus/internal/httpserver"
	"github.com/orpheus-agents/orpheus/internal/migrate"
	"github.com/orpheus-agents/orpheus/internal/store"
	"github.com/orpheus-agents/orpheus/internal/worker"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}
func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "--version" {
		_, err := fmt.Fprintln(out, "orpheus 0.1.0")
		return err
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		_, err := fmt.Fprintln(out, "Usage: orpheus <serve|worker|broker|migrate|healthcheck>\nAll application configuration is supplied through environment variables.")
		return err
	}
	if args[0] == "healthcheck" {
		flags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		host := flags.String("host", envDefault("ORPHEUS_SYSTEM_HOST", "0.0.0.0"), "System HTTP host")
		port := flags.String("port", envDefault("ORPHEUS_SYSTEM_PORT", "9100"), "System HTTP port")
		if err := parseFlags(flags, args[1:], out); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if err := validatePort(*port); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected healthcheck arguments")
		}
		probeHost := *host
		switch probeHost {
		case "", "0.0.0.0":
			probeHost = "127.0.0.1"
		case "::":
			probeHost = "::1"
		}
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(probeHost, *port)+"/ready", nil)
		if err != nil {
			return fmt.Errorf("invalid readiness probe URL (%s)", diagnostic.Describe(err))
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return errors.New("readiness probe failed")
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != 200 {
			return errors.New("service is not ready")
		}
		return nil
	}
	if args[0] != "serve" && args[0] != "worker" && args[0] != "broker" && args[0] != "migrate" {
		return errors.New("unknown command")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	host := flags.String("host", envDefault("ORPHEUS_HOST", "0.0.0.0"), "HTTP bind host")
	port := flags.String("port", envDefault("ORPHEUS_PORT", "8000"), "HTTP port")
	var systemHost, systemPort string
	if args[0] == "serve" || args[0] == "broker" {
		flags.StringVar(&systemHost, "system-host", envDefault("ORPHEUS_SYSTEM_HOST", "0.0.0.0"), "System HTTP bind host")
		flags.StringVar(&systemPort, "system-port", envDefault("ORPHEUS_SYSTEM_PORT", "9100"), "System HTTP port")
	}
	var migrationsDir string
	if args[0] == "migrate" {
		flags.StringVar(&migrationsDir, "dir", envDefault("ORPHEUS_MIGRATIONS_DIR", "migrations"), "SQL migrations directory")
	}
	if err := parseFlags(flags, args[1:], out); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if args[0] == "serve" || args[0] == "broker" {
		if err := validatePort(*port); err != nil {
			return err
		}
		if err := validatePort(systemPort); err != nil {
			return fmt.Errorf("system listener: %w", err)
		}
	}
	settings, err := config.Load()
	if err != nil {
		return err
	}
	if args[0] == "migrate" {
		if flags.NArg() > 1 {
			return errors.New("unexpected migration arguments")
		}
		command := "up"
		if flags.NArg() > 0 {
			command = flags.Arg(0)
		}
		if command != "up" && command != "down" && command != "reset" {
			return errors.New("migrate accepts up, down, or reset")
		}
		if err := migrate.Run(ctx, settings.DatabaseURL, command, migrationsDir); err != nil {
			return migrationFailure(err)
		}
		return nil
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	poolConfig, err := config.DatabasePoolConfig(settings.DatabaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	if args[0] == "broker" {
		return runBroker(ctx, settings, pool, net.JoinHostPort(*host, *port), net.JoinHostPort(systemHost, systemPort))
	}
	profiles, cipher, err := settings.Runtime(args[0] == "serve")
	if err != nil {
		return fmt.Errorf("invalid runtime configuration (%s)", diagnostic.Describe(err))
	}
	storage := &store.Store{Pool: pool, Settings: settings, Deployment: profiles, Cipher: cipher}
	if args[0] == "serve" {
		storage.BrokerCipher, err = config.BrokerCipher()
		if err != nil {
			return err
		}
	}
	if err := storage.ValidateCredentialStores(ctx); err != nil {
		return fmt.Errorf("invalid account configuration (%s)", diagnostic.Describe(err))
	}
	if args[0] == "worker" {
		platform, err := agentbox.New()
		if err != nil {
			return errors.New("invalid AgentBox configuration")
		}
		if err := worker.Run(ctx, storage, platform); err != nil {
			return fmt.Errorf("worker stopped: storage ownership or connectivity failed (%s)", diagnostic.Describe(err))
		}
		return nil
	}
	streams, stopStreams := context.WithCancel(context.Background())
	defer stopStreams()
	metrics := httpserver.NewHTTPMetrics()
	handler, err := httpserver.Handler(storage, streams, metrics)
	if err != nil {
		return fmt.Errorf("HTTP initialization failed (%s)", diagnostic.Describe(err))
	}
	server := &http.Server{Addr: net.JoinHostPort(*host, *port), Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	server.RegisterOnShutdown(stopStreams)
	var ready atomic.Bool
	system := &http.Server{Addr: net.JoinHostPort(systemHost, systemPort), Handler: httpserver.SystemHandler(&ready, metrics, storage.AccountLimits), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 12}
	if err := serve(ctx, server, system, &ready); err != nil {
		return fmt.Errorf("HTTP server failed (%s)", diagnostic.Describe(err))
	}
	return nil
}

func migrationFailure(err error) error {
	if _, ok := errors.AsType[*migrate.LockError](err); ok {
		return fmt.Errorf("database migration failed: cannot acquire migration lock (%s)", diagnostic.Describe(err))
	}
	return fmt.Errorf("database migration failed (%s)", diagnostic.Describe(err))
}

func envDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
func validatePort(value string) error {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("HTTP port must be between 1 and 65535")
	}
	return nil
}
