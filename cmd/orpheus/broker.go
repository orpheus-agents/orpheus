package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/orpheus-agents/orpheus/internal/broker"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/httpserver"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

func runBroker(ctx context.Context, settings config.Settings, pool *pgxpool.Pool, publicAddr, systemAddr string) error {
	p, err := config.LoadDeployment(settings.ConfigFile)
	if err != nil {
		return errors.New("invalid broker deployment configuration")
	}
	key, err := token.ParseKey(os.Getenv("BROKER_SIGNING_KEY"))
	if err != nil {
		return err
	}
	h := broker.New(p, key, db.New(pool))
	var ready atomic.Bool
	public := &http.Server{Addr: publicAddr, Handler: h, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, DisableGeneralOptionsHandler: true}
	system := &http.Server{Addr: systemAddr, Handler: httpserver.SystemMux(&ready, h.Metrics()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 12}
	return serve(ctx, public, system, &ready)
}
