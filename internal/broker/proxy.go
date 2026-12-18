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
	"sync"
	"sync/atomic"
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

// ReverseProxy relays 1xx responses before ModifyResponse. Apply the same
// origin policy to interim and final headers.
type responseWriter struct{ http.ResponseWriter }

func (w responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w responseWriter) WriteHeader(status int) {
	h := w.Header()
	h.Del("Set-Cookie")
	h.Set("Cache-Control", "no-store")
	h.Del("CDN-Cache-Control")
	h.Del("Surrogate-Control")
	w.ResponseWriter.WriteHeader(status)
}

// ReverseProxy closes the request body before net/http writes the last
// response chunk and trailers. Interrupt a pending HTTP/1 read instead of
// waiting for the client to finish an upload after an early reply.
type upload struct {
	io.ReadCloser
	done      atomic.Bool
	closeBody func() error
}

func newUpload(body io.ReadCloser, control *http.ResponseController) *upload {
	u := &upload{ReadCloser: body}
	// Transport and ReverseProxy can both close the body.
	u.closeBody = sync.OnceValue(func() error {
		if !u.done.Load() {
			_ = control.SetReadDeadline(time.Now())
		}
		return body.Close()
	})
	return u
}

func (u *upload) Read(p []byte) (int, error) {
	n, err := u.ReadCloser.Read(p)
	if err != nil {
		u.done.Store(true)
	}
	return n, err
}

func (u *upload) Close() error { return u.closeBody() }

func (h *Handler) forward(w http.ResponseWriter, r *http.Request, e *event, s config.Service, values map[string]string, until time.Time) {
	ctx, cancel := context.WithDeadline(r.Context(), until)
	defer cancel()
	control := http.NewResponseController(w)
	// Include 100 Continue and 103 Early Hints in the forwarding deadline.
	_ = control.SetWriteDeadline(until)
	if r.ContentLength != 0 {
		// HTTP/1 otherwise drains the upload before relaying an early reply.
		_ = control.EnableFullDuplex()
		_ = control.SetReadDeadline(until)
		if r.ProtoMajor == 1 {
			r.Body = newUpload(r.Body, control)
		}
	}
	proxy := httputil.ReverseProxy{
		Transport: h.transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		Rewrite:   func(pr *httputil.ProxyRequest) { rewrite(pr, s, values) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return errors.New("protocol switch not supported")
			}
			filterRedirect(resp)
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
			e.fail(w, r, status, outcome)
		},
	}
	if r.ContentLength != 0 {
		// Flush even a fixed-length reply before the transport closes the upload.
		proxy.FlushInterval = -1
	}
	// A failed copy after headers must close the stream, not write another response.
	defer func() {
		if v := recover(); v != nil {
			e.Outcome, _ = failure(r.Context(), nil, until)
			panic(v)
		}
	}()
	proxy.ServeHTTP(responseWriter{w}, r.WithContext(ctx))
	// Deliver small buffered responses within the access window, before the
	// history insert. ReverseProxy already flushes streaming responses.
	if e.Outcome == "upstream" {
		if err := control.Flush(); err != nil {
			e.Outcome, _ = failure(r.Context(), err, until)
			panic(http.ErrAbortHandler)
		}
	}
}
