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
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/store"
	"github.com/orpheus-agents/orpheus/internal/store/db"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Queries interface {
	BrokerService(context.Context, db.BrokerServiceParams) (db.BrokerServiceRow, error)
	BrokerAccess(context.Context, db.BrokerAccessParams) (db.BrokerAccessRow, error)
	RecordBrokerRequest(context.Context, db.RecordBrokerRequestParams) (int64, error)
}

type Handler struct {
	writes     sync.WaitGroup
	deployment config.Deployment
	key        *token.Key
	queries    Queries
	cipher     *secret.Cipher
	transport  *http.Transport
	count      *prometheus.CounterVec
	duration   *prometheus.HistogramVec
}

func New(p config.Deployment, key *token.Key, q Queries, cipher *secret.Cipher) *Handler {
	labels := []string{"service", "outcome"}
	h := &Handler{
		deployment: p, key: key, queries: q,
		cipher: cipher,
		transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 120 * time.Second,
			IdleConnTimeout: 60 * time.Second, DisableCompression: true,
		},
		count:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "orpheus_broker_requests_total", Help: "Broker requests."}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "orpheus_broker_request_duration_seconds", Help: "Broker request duration."}, labels),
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
	for name, values := range r.Header {
		name = http.CanonicalHeaderKey(name)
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
	s, encrypted, err := h.service(r.Context(), id)
	if err != nil {
		e.fail(w, r, 503, "unavailable")
		return
	}
	e.code = s.Code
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
	switch r.Method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE":
		e.Method = r.Method
	default:
		e.Method = "[REDACTED]"
	}
	if !time.Now().Before(access.AccessUntil) || r.Method == http.MethodConnect || r.URL.IsAbs() || !strings.HasPrefix(r.RequestURI, "/") || len(r.Header.Values("Upgrade")) != 0 {
		e.fail(w, r, 403, "denied")
		return
	}
	values := map[string]string{}
	if encrypted != nil {
		values, err = h.cipher.DecryptService(id, encrypted)
		if err != nil {
			e.fail(w, r, 503, "unavailable")
			return
		}
	} else {
		for field, name := range h.deployment.FileSources[e.code] {
			values[field] = os.Getenv(name)
		}
	}
	for field := range s.Credentials {
		if values[field] == "" {
			e.fail(w, r, 503, "unavailable")
			return
		}
	}
	redactor := h.redactor()
	for _, v := range values {
		redactor.Add(v)
	}
	e.Method, _ = redactor.Clean(r.Method)
	e.RequestTarget = target(r.URL, redactor)
	h.forward(w, r, &e, s, values, access.AccessUntil)
}

// A file UUID stops granting access as soon as the database owns its code.
func (h *Handler) service(ctx context.Context, id uuid.UUID) (config.Service, *secret.Value, error) {
	code := h.deployment.ServiceCodeByID[id]
	row, err := h.queries.BrokerService(ctx, db.BrokerServiceParams{ID: id, FileCode: code})
	if errors.Is(err, pgx.ErrNoRows) {
		v := h.deployment.Services[code]
		v.Code = code
		return v, nil, nil
	}
	if err != nil || row.Service.ID != id || row.Service.Delivery != "broker" {
		return config.Service{}, nil, err
	}
	v, err := store.ServiceSettings(row.Service)
	return v, &secret.Value{Nonce: row.Nonce, Ciphertext: row.Ciphertext}, err
}

func (h *Handler) redactor() *diagnostic.Redactor {
	r := new(diagnostic.Redactor)
	r.Add(os.Getenv("BROKER_SIGNING_KEY"), os.Getenv("BROKER_ENCRYPTION_KEY"))
	for code, fields := range h.deployment.FileSources {
		if h.deployment.Services[code].Broker != nil {
			for _, name := range fields {
				r.Add(os.Getenv(name))
			}
		}
	}
	return r
}
