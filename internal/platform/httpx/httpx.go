// Package httpx holds shared HTTP helpers: JSON responses, error envelopes, and
// list-query parsing. These mirror the telemetry backend's writeJSON /
// {"error": ...} conventions so both services feel identical to callers.
package httpx

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
)

// ClientIP is the client address the trusted proxy recorded
// (middleware.ClientIPFromXFFTrustedProxies), shared by the rate limits and
// the share-link access log so both see the same address.
//
// Falls back to the TCP peer when the header is absent, which happens for a
// request that did not come through the ALB — a health check from inside the
// VPC, or anything reaching the task directly. For those the peer IS the
// client, so it is the right key; httprate.KeyByIP is not used for it because
// that helper is deprecated precisely for the proxied case handled above.
func ClientIP(r *http.Request) string {
	if ip := middleware.GetClientIP(r.Context()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// JSON writes v as a JSON response with the given status code.
func JSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Error writes a standard error envelope: {"error": "<msg>"}.
func Error(w http.ResponseWriter, code int, msg string) {
	JSON(w, code, map[string]string{"error": msg})
}

// ErrorCode writes Error's envelope plus a code a client can branch on and, for
// an input error, the path of the field that caused it.
func ErrorCode(w http.ResponseWriter, status int, code, field, msg string) {
	body := map[string]string{"error": msg, "code": code}
	if field != "" {
		body["field"] = field
	}
	JSON(w, status, body)
}

// InvalidQuery answers 400 INVALID_QUERY, naming the parameter when err is a
// ParamError.
func InvalidQuery(w http.ResponseWriter, err error) {
	field := ""
	var pe *ParamError
	if errors.As(err, &pe) {
		field = pe.Param
	}
	ErrorCode(w, http.StatusBadRequest, "INVALID_QUERY", field, err.Error())
}

// QueryID reads an optional id from the query string; nil when absent.
func QueryID(q url.Values, param string) (*int64, error) {
	v := q.Get(param)
	if v == "" {
		return nil, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, &ParamError{param, param + " must be a whole number"}
	}
	return &id, nil
}

// DecodeJSON reads and unmarshals a JSON request body into dst.
func DecodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// List is the standard list-endpoint response envelope.
type List[T any] struct {
	Items []T   `json:"items"`
	Total int64 `json:"total"`
}

// ListParams captures the common list query params (?limit=&offset=&q=&status=).
type ListParams struct {
	Limit  int
	Offset int
	Q      string
	Status string
}

const (
	defaultLimit = 50
	maxLimit     = 500
)

// CORS returns middleware that allows browser requests from the given origins.
// An empty allowlist reflects any Origin (local dev). With a non-empty list only
// matching origins are allowed. Credentials are permitted so cookie-based auth
// works; preflight OPTIONS requests are answered directly.
func CORS(origins []string) func(http.Handler) http.Handler {
	allow := make(map[string]bool, len(origins))
	for _, o := range origins {
		allow[o] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" && (len(allow) == 0 || allow[origin]) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Max-Age", "86400")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ParseList extracts pagination + search params from the request query string,
// clamping limit to a safe range.
func ParseList(r *http.Request) ListParams {
	q := r.URL.Query()
	p := ListParams{
		Limit:  defaultLimit,
		Offset: 0,
		Q:      strings.TrimSpace(q.Get("q")),
		Status: strings.TrimSpace(q.Get("status")),
	}
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		p.Limit = v
	}
	if p.Limit > maxLimit {
		p.Limit = maxLimit
	}
	if v, err := strconv.Atoi(q.Get("offset")); err == nil && v >= 0 {
		p.Offset = v
	}
	return p
}
