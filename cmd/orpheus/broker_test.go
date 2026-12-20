package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/broker"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

func TestBrokerKeepAliveOutlastsProxy(t *testing.T) {
	server := brokerServer(":0", http.NotFoundHandler(), time.Second)
	if server.IdleTimeout <= time.Minute {
		t.Fatalf("broker idle timeout %v must exceed 60s", server.IdleTimeout)
	}
}

func TestBrokerCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orpheus.toml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_CONFIG_FILE", path)
	t.Setenv("DATABASE_URL", "postgres://localhost/broker")
	t.Setenv("ENV_ENCRYPTION_KEY", "")
	t.Setenv("BROKER_SIGNING_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"broker"}, io.Discard); err == nil || !strings.Contains(err.Error(), "BROKER_SIGNING_KEY") {
		t.Fatal(err)
	}
	t.Setenv("BROKER_SIGNING_KEY", base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err := run(ctx, []string{"broker"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

type shutdownHistory struct {
	result chan db.RecordBrokerRequestParams
}

func (shutdownHistory) BrokerAccess(context.Context, db.BrokerAccessParams) (db.BrokerAccessRow, error) {
	return db.BrokerAccessRow{RunID: uuid.New(), Phase: "agent", AccessUntil: time.Now().Add(time.Minute)}, nil
}
func (s shutdownHistory) RecordBrokerRequest(ctx context.Context, row db.RecordBrokerRequestParams) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	s.result <- row
	return 1, nil
}

func TestBrokerDrainsHistory(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	history := shutdownHistory{result: make(chan db.RecordBrokerRequestParams, 1)}
	t.Setenv("UPSTREAM_TOKEN", "permanent")
	key, err := token.ParseKey(base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	deployment := config.Deployment{FileSources: map[string]map[string]string{"demo": {"key": "UPSTREAM_TOKEN"}}, ServiceCodeByID: map[uuid.UUID]string{id: "demo"}, Services: map[string]config.Service{
		"demo": {ID: id, Endpoint: upstream.URL, Delivery: "broker", Broker: &config.BrokerConfig{Auth: "bearer"}, Credentials: map[string]string{"key": "UPSTREAM_TOKEN"}},
	}}
	handler := broker.New(deployment, key, history, nil)
	server := brokerServer("127.0.0.1:0", handler, 20*time.Millisecond)
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", server.Addr)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+listener.Addr().String()+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key.Sign(uuid.New(), id))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 202 {
		t.Fatal(res.StatusCode)
	}
	if err := server.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	handler.Wait()
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
	select {
	case event := <-history.result:
		if event.Outcome != "transport_error" || event.HttpStatus == nil || *event.HttpStatus != 202 {
			t.Fatal(event)
		}
	default:
		t.Fatal("shutdown returned before recording stream history")
	}
}

func (shutdownHistory) BrokerService(context.Context, db.BrokerServiceParams) (db.BrokerServiceRow, error) {
	return db.BrokerServiceRow{}, pgx.ErrNoRows
}
