package broker

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus/internal/config"
)

// Rewrite only the origin. The endpoint path is already present in the
// sandbox URL. ReverseProxy strips hop-by-hop fields before calling Rewrite.
func rewrite(pr *httputil.ProxyRequest, s config.Service, values map[string]string) {
	origin, _ := url.Parse(s.Endpoint) // Validated at deployment load.
	out := pr.Out
	out.URL.Scheme, out.URL.Host, out.Host = origin.Scheme, origin.Host, origin.Host
	out.URL.RawQuery = pr.In.URL.RawQuery
	out.Trailer = nil
	// All services share the same origin. A client's cookie jar cannot
	// distinguish them by their session/service tokens.
	out.Header.Del("Cookie")
	for k := range out.Header {
		if strings.HasPrefix(k, "X-Forwarded-") || k == "X-Real-Ip" || k == "Via" || k == "Forwarded" || k == "Authorization" {
			out.Header.Del(k)
		}
	}
	if s.Broker.Auth == "basic" {
		out.SetBasicAuth(values["username"], values["password"])
		return
	}
	for _, value := range values {
		if s.Broker.Auth == "bearer" {
			out.Header.Set("Authorization", "Bearer "+value)
		} else {
			out.Header.Set(*s.Broker.Header, value)
		}
	}
}

func failure(ctx context.Context, err error, deadline time.Time) (string, int) {
	if !time.Now().Before(deadline) {
		return "timeout", 504
	}
	if errors.Is(context.Cause(ctx), http.ErrServerClosed) {
		return "transport_error", 502
	}
	if ctx.Err() != nil {
		return "client_disconnected", 0
	}
	timeout, ok := errors.AsType[net.Error](err)
	if ok && timeout.Timeout() {
		return "timeout", 504
	}
	return "transport_error", 502
}

func (h *Handler) forward(w http.ResponseWriter, r *http.Request, e *event, s config.Service, values map[string]string, until time.Time) {
	ctx, cancel := context.WithDeadline(r.Context(), until)
	defer cancel()
	control := http.NewResponseController(w)
	if r.ContentLength != 0 {
		_ = control.SetReadDeadline(until)
	}
	proxy := httputil.ReverseProxy{
		Transport: h.transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		Rewrite:   func(pr *httputil.ProxyRequest) { rewrite(pr, s, values) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return errors.New("protocol switch not supported")
			}
			resp.Header.Del("Set-Cookie")
			resp.Header.Set("Cache-Control", "no-store")
			resp.Header.Del("CDN-Cache-Control")
			resp.Header.Del("Surrogate-Control")
			_ = control.SetWriteDeadline(until)
			e.HttpStatus = new(int16(resp.StatusCode))
			e.Outcome = "upstream"
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			outcome, status := failure(r.Context(), err, until)
			if status == 0 {
				e.Outcome = outcome
				return
			}
			e.fail(w, status, outcome)
		},
	}
	// A failed copy after headers must close the stream, not write another response.
	defer func() {
		if v := recover(); v != nil {
			e.Outcome, _ = failure(r.Context(), nil, until)
			panic(v)
		}
	}()
	proxy.ServeHTTP(w, r.WithContext(ctx))
	// Deliver small buffered responses within the access window, before the
	// history insert. ReverseProxy already flushes streaming responses.
	if e.Outcome == "upstream" {
		if err := control.Flush(); err != nil {
			e.Outcome, _ = failure(r.Context(), err, until)
			panic(http.ErrAbortHandler)
		}
	}
}
