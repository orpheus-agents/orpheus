package broker

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/diagnostic"
)

// Build a diagnostic copy. Never re-encode or redact the forwarded request.
func (h *Handler) target(u *url.URL) *string {
	path := u.EscapedPath()
	if len(path)+len(u.RawQuery) > diagnostic.MaxInputBytes {
		return nil
	}
	for _, v := range []string{path, u.Path} {
		if clean, ok := h.redactor.Clean(v); !ok || clean != v {
			return nil
		}
	}
	if u.RawQuery == "" {
		return &path
	}
	pairs := strings.Split(u.RawQuery, "&")
	for i, raw := range pairs {
		k, v, hasValue := strings.Cut(raw, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			return nil
		}
		value, err := url.QueryUnescape(v)
		if err != nil {
			return nil
		}
		safe, ok := h.redactor.Clean(name)
		if !ok {
			return nil
		}
		if safe != name {
			pairs[i] = "[REDACTED]"
			continue
		}
		pair := name + "=" + value
		clean, ok := h.redactor.Clean(pair)
		if !ok {
			return nil
		}
		pairs[i] = url.QueryEscape(name)
		if hasValue {
			if clean != pair {
				pairs[i] += "=[REDACTED]"
			} else {
				pairs[i] += "=" + url.QueryEscape(value)
			}
		}
	}
	return new(path + "?" + strings.Join(pairs, "&"))
}

func (h *Handler) finish(ctx context.Context, e *event) {
	elapsed := time.Since(e.StartedAt)
	e.DurationMs = int(elapsed.Milliseconds())
	h.count.WithLabelValues(e.code, e.Outcome).Inc()
	h.duration.WithLabelValues(e.code, e.Outcome).Observe(elapsed.Seconds())
	logger := slog.With("service", e.code, "outcome", e.Outcome, "duration_ms", e.DurationMs)
	if e.HttpStatus != nil {
		logger = logger.With("http_status", *e.HttpStatus)
	}
	if e.session != uuid.Nil {
		logger = logger.With("session_id", e.session, "service_id", e.ServiceID)
	}
	if e.RunID != uuid.Nil {
		logger = logger.With("run_id", e.RunID, "phase", e.Phase, "method", e.Method)
		if e.RequestTarget != nil {
			path, _, _ := strings.Cut(*e.RequestTarget, "?")
			logger = logger.With("path", path)
		}
		// HTTP/1 writes the terminating chunk and trailers only after ServeHTTP
		// returns. Keep that path independent of database latency.
		row := e.RecordBrokerRequestParams
		h.writes.Go(func() {
			write, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			id, err := h.queries.RecordBrokerRequest(write, row)
			if err != nil {
				logger.ErrorContext(write, "Failed to record broker request")
				return
			}
			logger.InfoContext(write, "Broker request", "broker_request_id", id)
		})
		return
	}
	logger.InfoContext(ctx, "Broker request")
}

// Wait for pending writes after the HTTP server has drained its handlers.
func (h *Handler) Wait() { h.writes.Wait() }
