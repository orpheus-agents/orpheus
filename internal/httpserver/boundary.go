package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/orpheus-agents/orpheus/internal/agentbox"
	"github.com/orpheus-agents/orpheus/internal/api"
	"github.com/orpheus-agents/orpheus/internal/browserauth"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store"
)

type responseWriter struct {
	http.ResponseWriter
	written bool
	status  int
}

func (w *responseWriter) WriteHeader(code int) {
	if !w.written && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
		w.written = true
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func writeError(w http.ResponseWriter, err error) {
	if tracked, ok := w.(*responseWriter); ok && tracked.written {
		return
	}
	problem, ok := errors.AsType[*session.APIError](err)
	if !ok {
		problem = session.Problem(503, "storage_unavailable", "Storage is temporarily unavailable.")
	}
	if problem.Problem.Details == nil {
		problem.Problem.Details = []session.Detail{}
	}
	w.Header().Set("Content-Type", "application/json")
	if problem.Status == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(problem.Status)
	_ = json.NewEncoder(w).Encode(struct {
		Error session.Error `json:"error"`
	}{problem.Problem})
}
func Handler(s *store.Store, streams context.Context, metrics *HTTPMetrics) (http.Handler, error) {
	auth, err := browserauth.New(s.Settings.BrowserAuth, s.Pool)
	if err != nil {
		return nil, err
	}
	spec, err := api.GetSpec()
	if err != nil {
		return nil, err
	}
	spec.Servers = nil
	router, err := legacy.NewRouter(spec)
	if err != nil {
		return nil, err
	}
	validationError := func(w http.ResponseWriter, _ *http.Request, err error) {
		writeError(w, validationProblem(err))
	}
	verifier, err := agentbox.NewTemplateVerifier()
	if err != nil {
		return nil, err
	}
	strict := api.NewStrictHandlerWithOptions(&Server{Store: s, streams: streams, auth: auth, templates: verifier}, []api.StrictMiddlewareFunc{browserRequestMiddleware}, api.StrictHTTPServerOptions{RequestErrorHandlerFunc: validationError, ResponseErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) { writeError(w, err) }})
	generated := api.HandlerWithOptions(strict, api.StdHTTPServerOptions{ErrorHandlerFunc: validationError})
	return http.HandlerFunc(func(base http.ResponseWriter, r *http.Request) {
		w := &responseWriter{ResponseWriter: base}
		route, params, routeErr := router.FindRoute(r)
		routeName := "unmatched"
		if routeErr == nil {
			routeName = route.Path
		}
		if r.URL.Path == "/openapi.json" && r.Method == http.MethodGet {
			routeName = "/openapi.json"
		}
		// Keep early returns inside the boundary. Count only after it returns,
		// including after an SSE stream closes; panics retain net/http behavior.
		func() {
			if strings.HasPrefix(r.URL.Path, "/api/v1") || strings.HasPrefix(r.URL.Path, "/auth/") || r.URL.Path == "/saml/metadata" {
				w.Header().Set("Cache-Control", "no-store")
			}
			if r.URL.Path == "/openapi.json" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(spec)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1") {
				var audit *templateAudit
				if r.URL.Path != "/api/v1/auth/session" {
					operation := ""
					if routeErr == nil {
						operation = route.Operation.OperationID
					}
					if operation == "CreateTemplate" || operation == "UpdateTemplate" || operation == "DeleteTemplate" {
						audit = newTemplateAudit(operation, r)
						r = r.WithContext(context.WithValue(r.Context(), templateAuditKey{}, audit))
						defer func() { audit.log(r.Context(), w.status) }()
					}
					identity, err := authorize(r, auth, s.Settings.PublicAPIKeys, operation)
					if audit != nil {
						audit.identify(r, auth.Mode(), identity, err)
					}
					if err != nil {
						writeError(w, err)
						return
					}
					if identity != nil {
						r = r.WithContext(context.WithValue(r.Context(), browserIdentityKey{}, identity))
					}
				}

				if r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut {
					raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.Settings.MaxRequestBytes))
					if err != nil {
						if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
							writeError(w, session.Problem(413, "request_too_large", "Request body is too large."))
						} else {
							writeError(w, session.Problem(400, "invalid_json", "Invalid request body."))
						}
						return
					}
					if len(raw) > 0 {
						media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
						if err != nil || media != "application/json" {
							writeError(w, session.Problem(415, "unsupported_media_type", "Invalid request body."))
							return
						}
						if strings.HasSuffix(r.URL.Path, "/cancel") || validateJSON(raw) != nil {
							writeError(w, session.Problem(400, "invalid_json", "Invalid request body."))
							return
						}
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					if audit != nil {
						audit.setFields(raw)
					}
				}
				if routeErr == nil {
					query, queryErr := url.ParseQuery(r.URL.RawQuery)
					if queryErr != nil && (route.Operation.OperationID == "GetServices" || route.Operation.OperationID == "GetTemplates" || route.Operation.OperationID == "ListSessions") {
						problem := session.Problem(422, "validation_error", "Malformed query.")
						problem.Problem.Details = []session.Detail{{Path: []any{"query"}, Code: "invalid_value"}}
						writeError(w, problem)
						return
					}
					for _, parameter := range route.Operation.Parameters {
						p := parameter.Value
						if p == nil || p.In != "query" || len(query[p.Name]) < 2 {
							continue
						}
						if !p.Schema.Value.Type.Is("array") || p.Explode == nil || !*p.Explode {
							problem := session.Problem(422, "validation_error", "Query parameters must occur once.")
							problem.Problem.Details = []session.Detail{{Path: []any{"query", p.Name}, Code: "invalid_value"}}
							writeError(w, problem)
							return
						}
					}
					input := &openapi3filter.RequestValidationInput{Request: r, PathParams: params, Route: route, Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, SkipSettingDefaults: true}}
					if err := openapi3filter.ValidateRequest(r.Context(), input); err != nil {
						validationError(w, r, err)
						return
					}
				}
			}
			generated.ServeHTTP(w, r)
		}()
		metrics.observe(r.Method, routeName, w.status)
	}), nil
}

func validationProblem(err error) *session.APIError {
	p := session.Problem(422, "validation_error", "Request validation failed.")
	detail := session.Detail{Path: []any{"body"}, Code: "invalid_value"}
	// Generated decoding can reject integers that schema validation accepted
	// after float64 rounding. Keep the field path without exposing its value.
	if decoded, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && decoded.Field != "" {
		for segment := range strings.SplitSeq(decoded.Field, ".") {
			detail.Path = append(detail.Path, segment)
		}
	}
	if request, ok := errors.AsType[*openapi3filter.RequestError](err); ok && request.Parameter != nil {
		detail.Path = []any{request.Parameter.In, request.Parameter.Name}
		if errors.Is(err, openapi3filter.ErrInvalidRequired) {
			detail.Code = "required"
		}
	}
	if schema, ok := errors.AsType[*openapi3.SchemaError](err); ok {
		for _, segment := range schema.JSONPointer() {
			if index, err := strconv.Atoi(segment); err == nil {
				detail.Path = append(detail.Path, index)
			} else {
				detail.Path = append(detail.Path, segment)
			}
		}
		switch schema.SchemaField {
		case "type":
			detail.Code = "invalid_type"
		case "required":
			detail.Code = "required"
		case "additionalProperties":
			detail.Code = "unknown_field"
		}
	}
	if len(detail.Path) == 4 && detail.Path[0] == "body" && detail.Path[1] == "messages" && detail.Path[3] == "metadata" && detail.Code == "invalid_value" {
		detail.Code = "invalid_type"
	}
	p.Problem.Details = []session.Detail{detail}
	return p
}

// encoding/json replaces malformed UTF-8 and accepts duplicate object keys.
// Reject both before schema validation or generated decoding loses information.
func validateJSON(raw []byte) error {
	if !utf8.Valid(raw) {
		return errors.New("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 256 {
			return errors.New("JSON nesting limit")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			keys := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || keys[name] {
					return errors.New("duplicate JSON key")
				}
				keys[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}
