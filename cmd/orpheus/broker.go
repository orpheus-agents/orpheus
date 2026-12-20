package main

import (
	"context"
	"errors"
	"net"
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

// Keep connections alive beyond the proxy's 60-second idle timeout.
const brokerIdleTimeout = 90 * time.Second

func runBroker(ctx context.Context, settings config.Settings, pool *pgxpool.Pool, publicAddr, systemAddr string) error {
	p, err := config.LoadDeployment(settings.ConfigFile)
	if err != nil {
		return errors.New("invalid broker deployment configuration")
	}
	key, err := token.ParseKey(os.Getenv("BROKER_SIGNING_KEY"))
	if err != nil {
		return err
	}
	cipher, err := config.BrokerCipher()
	if err != nil {
		return err
	}
	h := broker.New(p, key, db.New(pool), cipher)
	defer h.Wait()
	var ready atomic.Bool
	public := brokerServer(publicAddr, h, 7*time.Second)
	system := &http.Server{Addr: systemAddr, Handler: httpserver.SystemMux(&ready, h.Metrics()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: brokerIdleTimeout, MaxHeaderBytes: 1 << 12}
	return serve(ctx, public, system, &ready)
}

// Leave room in the shared ten-second shutdown window for the bounded
// two-second history write and for net/http to finish draining connections.
func brokerServer(addr string, h http.Handler, grace time.Duration) *http.Server {
	streams, stop := context.WithCancelCause(context.Background())
	server := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: brokerIdleTimeout, DisableGeneralOptionsHandler: true,
		BaseContext: func(net.Listener) context.Context { return streams }}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Context cancellation alone cannot interrupt a blocked upload or write.
		done := make(chan struct{})
		unregister := context.AfterFunc(streams, func() {
			defer close(done)
			c := http.NewResponseController(w)
			now := time.Now()
			_ = c.SetReadDeadline(now)
			_ = c.SetWriteDeadline(now)
		})
		defer func() {
			if !unregister() {
				<-done
			}
		}()
		h.ServeHTTP(w, r)
	})
	server.RegisterOnShutdown(func() { time.AfterFunc(grace, func() { stop(http.ErrServerClosed) }) })
	return server
}
