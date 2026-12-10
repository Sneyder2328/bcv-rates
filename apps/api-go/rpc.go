package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

type identity struct {
	uid     string
	trusted bool
}
type handler func(context.Context, identity, arguments) (any, error)
type access int

const (
	public access = iota
	userOnly
	userOrServer
)

type procedure struct {
	method string
	access access
	input  inputSchema
	call   handler
}
type fault struct {
	status  int
	code    string
	number  int
	message string
}

func (f fault) Error() string        { return f.message }
func invalid(message string) error   { return fault{400, "BAD_REQUEST", -32600, message} }
func denied() error                  { return fault{401, "UNAUTHORIZED", -32001, "UNAUTHORIZED"} }
func forbidden(message string) error { return fault{403, "FORBIDDEN", -32003, message} }
func missing() error                 { return fault{404, "NOT_FOUND", -32004, "NOT_FOUND"} }

func failure(path string, err error) (any, int) {
	var f fault
	if !errors.As(err, &f) {
		log.Printf("%s: %v", path, err)
		f = fault{500, "INTERNAL_SERVER_ERROR", -32603, "INTERNAL_SERVER_ERROR"}
	}
	data := map[string]any{"code": f.code, "httpStatus": f.status}
	if path != "" {
		data["path"] = path
	}
	return map[string]any{"error": map[string]any{"message": f.message, "code": f.number, "data": data}}, f.status
}

func (s *service) invoke(ctx context.Context, user identity, method, name string, raw json.RawMessage) (any, int) {
	proc, ok := s.routes[name]
	if !ok {
		return failure(name, fault{404, "NOT_FOUND", -32004, fmt.Sprintf("No procedure found on path %q", name)})
	}
	if proc.method != method {
		return failure(name, fault{405, "METHOD_NOT_SUPPORTED", -32005, fmt.Sprintf("Unsupported %s-request to %s procedure at path %q", method, proc.kind(), name)})
	}
	if user.uid == "" && (proc.access == userOnly || (proc.access == userOrServer && !user.trusted)) {
		return failure(name, denied())
	}
	input, err := proc.input.parse(raw)
	if err != nil {
		return failure(name, err)
	}
	result, err := proc.call(ctx, user, input)
	if err != nil {
		return failure(name, err)
	}
	return map[string]any{"result": map[string]any{"data": result}}, 200
}

func (p procedure) kind() string {
	if p.method == http.MethodGet {
		return "query"
	}
	return "mutation"
}

func writeJSON(w http.ResponseWriter, value any, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("writing response: %v", err)
	}
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self';base-uri 'self';font-src 'self' https: data:;form-action 'self';frame-ancestors 'self';img-src 'self' data:;object-src 'none';script-src 'self';script-src-attr 'none';style-src 'self' https: 'unsafe-inline';upgrade-insecure-requests")
	h.Set("Origin-Agent-Cluster", "?1")
	h.Set("X-DNS-Prefetch-Control", "off")
	h.Set("X-Download-Options", "noopen")
	h.Set("X-Permitted-Cross-Domain-Policies", "none")
	h.Set("X-XSS-Protection", "0")
	h.Add("Vary", "Origin")
	if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(s.origins, origin) {
		h.Set("Access-Control-Allow-Origin", origin)
	}
	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Allow-Methods", "GET,HEAD,PUT,PATCH,POST,DELETE")
		h.Add("Vary", "Access-Control-Request-Headers")
		h.Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path == "/api/health" {
		if err := s.db.Ping(r.Context()); err != nil {
			writeJSON(w, map[string]bool{"ok": false}, 503)
			return
		}
		writeJSON(w, map[string]bool{"ok": true}, 200)
		return
	}
	paths, ok := strings.CutPrefix(r.URL.Path, "/api/trpc/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	batch := r.URL.Query().Get("batch") == "1"
	names := []string{paths}
	if batch {
		names = strings.Split(paths, ",")
		first := ""
		for _, name := range names {
			proc, exists := s.routes[name]
			if !exists {
				continue
			}
			kind := proc.kind()
			if first != "" && first != kind {
				v, status := failure("", invalid("Cannot mix procedure types in call: "+first+", "+kind))
				writeJSON(w, v, status)
				return
			}
			first = kind
		}
	}
	raw := []byte(r.URL.Query().Get("input"))
	if r.Method == http.MethodPost {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" {
			v, status := failure("", fault{415, "UNSUPPORTED_MEDIA_TYPE", -32015, "Expected application/json"})
			writeJSON(w, v, status)
			return
		}
		var err error
		raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 100<<10))
		if err != nil {
			v, status := failure("", fault{413, "PAYLOAD_TOO_LARGE", -32013, "Request too large"})
			writeJSON(w, v, status)
			return
		}
	}
	var inputs map[string]json.RawMessage
	var parseErr error
	if len(raw) > 0 {
		if batch {
			if err := json.Unmarshal(raw, &inputs); err != nil {
				parseErr = invalid("Invalid batch input")
			}
		} else if !json.Valid(raw) {
			parseErr = invalid("Invalid JSON")
		}
	}
	user := s.identify(r)
	results := make([]any, len(names))
	status := 0
	for i, name := range names {
		input := raw
		if batch {
			input = inputs[strconv.Itoa(i)]
		}
		var code int
		if parseErr != nil {
			results[i], code = failure(name, parseErr)
		} else {
			results[i], code = s.invoke(r.Context(), user, r.Method, name, input)
		}
		if i == 0 {
			status = code
		} else if status != code {
			status = 207
		}
	}
	if batch {
		writeJSON(w, results, status)
	} else {
		writeJSON(w, results[0], status)
	}
}
