// Package broker authorizes and forwards requests for sandbox services.
package broker

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/diagnostic"
	"github.com/orpheus-agents/orpheus/internal/store/db"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Queries interface {
	BrokerAccess(context.Context, db.BrokerAccessParams) (db.BrokerAccessRow, error)
	RecordBrokerRequest(context.Context, db.RecordBrokerRequestParams) (int64, error)
}

type Handler struct {
	writes     sync.WaitGroup
	deployment config.Deployment
	key        *token.Key
	queries    Queries
	headers    map[string]bool
	redactor   diagnostic.Redactor
	transport  *http.Transport
	count      *prometheus.CounterVec
	duration   *prometheus.HistogramVec
}

func New(p config.Deployment, key *token.Key, q Queries) *Handler {
	labels := []string{"service", "outcome"}
	h := &Handler{
		deployment: p, key: key, queries: q,
		headers: map[string]bool{"Authorization": true},
		transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 120 * time.Second,
			IdleConnTimeout: 60 * time.Second, DisableCompression: true,
		},
		count:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "orpheus_broker_requests_total", Help: "Broker requests."}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "orpheus_broker_request_duration_seconds", Help: "Broker request duration."}, labels),
	}
	h.redactor.Add(os.Getenv("BROKER_SIGNING_KEY"))
	for _, s := range p.Services {
		if s.Broker == nil {
			continue
		}
		if s.Broker.Header != nil {
			h.headers[http.CanonicalHeaderKey(*s.Broker.Header)] = true
		}
		for _, c := range s.Credentials {
			h.redactor.Add(os.Getenv(c.Env))
		}
	}
	return h
}

func (h *Handler) Metrics() http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		h.count, h.duration,
	)
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

type carrier struct{ auth, header, value string }

func (h *Handler) credential(r *http.Request) (carrier, bool) {
	var c carrier
	for name := range h.headers {
		values := r.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		// Another service can use an ordinary header as its token carrier.
		// Leave application metadata alone, but reject ambiguous or repeated
		// credentials before sending anything upstream.
		if name != "Authorization" && !slices.ContainsFunc(values, token.ContainsPrefix) {
			continue
		}
		if len(values) != 1 || c.auth != "" {
			return carrier{}, false
		}
		if name != "Authorization" {
			c = carrier{"header", name, values[0]}
			continue
		}
		scheme, value, ok := strings.Cut(values[0], " ")
		if !ok {
			return carrier{}, false
		}
		switch {
		case strings.EqualFold(scheme, "Bearer"):
			c = carrier{"bearer", "", value}
		case strings.EqualFold(scheme, "Basic"):
			u, p, ok := r.BasicAuth()
			if !ok || u != "broker" {
				return carrier{}, false
			}
			c = carrier{"basic", "", p}
		default:
			return carrier{}, false
		}
	}
	return c, c.auth != "" && len(r.Header.Values("Proxy-Authorization")) == 0
}

type event struct {
	db.RecordBrokerRequestParams
	session uuid.UUID
	code    string
}

func (e *event) fail(w http.ResponseWriter, r *http.Request, status int, outcome string) {
	e.Outcome = outcome
	e.HttpStatus = new(int16(status))
	// An expired read deadline can cancel the HTTP/1 connection context
	// through net/http's background read, even for a bodyless request.
	// Keep subsequent requests off that connection.
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	// HTTP/1 may drain an unread body while finalizing the response. Bound
	// that read even when the request never reached the proxy.
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now())
	// A pre-header timeout can expire the forwarding deadline. Bound the
	// broker's own error reply separately, without extending upstream access.
	_ = control.SetWriteDeadline(time.Now().Add(time.Second))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, http.StatusText(status), status)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e := event{StartedAt: time.Now(), Outcome: "denied"}
	defer h.finish(r.Context(), &e)
	c, ok := h.credential(r)
	if !ok {
		e.fail(w, r, 401, "denied")
		return
	}
	sid, id, ok := h.key.Verify(c.value)
	if !ok {
		e.fail(w, r, 401, "denied")
		return
	}
	e.session, e.ServiceID = sid, id
	e.code = h.deployment.ServiceCodeByID[id]
	s := h.deployment.Services[e.code]
	if s.Broker == nil {
		e.fail(w, r, 403, "denied")
		return
	}
	if c.auth != s.Broker.Auth || (s.Broker.Header != nil && !strings.EqualFold(*s.Broker.Header, c.header)) {
		e.fail(w, r, 401, "denied")
		return
	}
	access, err := h.queries.BrokerAccess(r.Context(), db.BrokerAccessParams{SessionID: sid, Code: e.code})
	if errors.Is(err, pgx.ErrNoRows) {
		e.fail(w, r, 403, "denied")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "Broker access lookup failed", "session_id", sid, "service", e.code, "error_type", diagnostic.Describe(err))
		e.fail(w, r, 503, "unavailable")
		return
	}
	e.RunID, e.Phase = access.RunID, access.Phase
	e.Method, _ = h.redactor.Clean(r.Method)
	e.RequestTarget = h.target(r.URL)
	if !time.Now().Before(access.AccessUntil) || r.Method == http.MethodConnect || r.URL.IsAbs() || !strings.HasPrefix(r.RequestURI, "/") || len(r.Header.Values("Upgrade")) != 0 {
		e.fail(w, r, 403, "denied")
		return
	}
	values := make(map[string]string, len(s.Credentials))
	for field, cred := range s.Credentials {
		v := os.Getenv(cred.Env)
		if v == "" {
			slog.ErrorContext(r.Context(), "Broker credential unavailable", "service", e.code, "env", cred.Env)
			e.fail(w, r, 503, "unavailable")
			return
		}
		values[field] = v
	}
	h.forward(w, r, &e, s, values, access.AccessUntil)
}
