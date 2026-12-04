package qos

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"gitslice.io/gitslice/internal/authctx"
)

// HTTPMiddleware enforces priority-based load shedding and per-tenant QoS
// fairness on HTTP, ConnectRPC, gRPC, and gRPC-Web handlers. On rejection it
// responds with HTTP 429 Too Many Requests and a Retry-After header (using
// Connect's protocol-aware ErrorWriter whenever supported by the request).
func (c *Controller) HTTPMiddleware() func(http.Handler) http.Handler {
	if c == nil || c.cfg.Disabled {
		return func(next http.Handler) http.Handler { return next }
	}
	errorWriter := connect.NewErrorWriter()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || IsExemptMethod(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			priority := Classify(r.Header.Get(PriorityHeader), r.URL.Path)
			tenant := c.httpTenantFromRequest(r)
			lease, err := c.Acquire(r.Context(), Request{
				Priority:  priority,
				Tenant:    tenant,
				Method:    r.URL.Path,
				Transport: "http",
			})
			if err != nil {
				writeHTTPQoSError(w, r, errorWriter, err)
				return
			}
			defer lease.Release()
			next.ServeHTTP(w, r.WithContext(WithPriority(r.Context(), priority)))
		})
	}
}

func writeHTTPQoSError(w http.ResponseWriter, r *http.Request, errorWriter *connect.ErrorWriter, err error) {
	var rej *RejectionError
	if !errors.As(err, &rej) {
		http.Error(w, "request canceled", http.StatusRequestTimeout)
		return
	}
	retrySecs := strconv.Itoa(rej.RetryAfterSeconds())
	msg := fmt.Sprintf("qos: request shed (%s, priority=%s, retry_after=%ss)", rej.Reason, rej.Priority, retrySecs)

	if errorWriter != nil && errorWriter.IsSupported(r) {
		connectErr := connect.NewError(connect.CodeResourceExhausted, errors.New(msg))
		connectErr.Meta().Set(RetryAfterHeader, retrySecs)
		connectErr.Meta().Set(ReasonHeader, string(rej.Reason))
		connectErr.Meta().Set("X-Gitslice-Priority", rej.Priority.String())
		_ = errorWriter.Write(w, r, connectErr)
		return
	}
	w.Header().Set(RetryAfterHeader, retrySecs)
	w.Header().Set(ReasonHeader, string(rej.Reason))
	w.Header().Set("X-Gitslice-Priority", rej.Priority.String())
	http.Error(w, msg, http.StatusTooManyRequests)
}

func (c *Controller) httpTenantFromRequest(r *http.Request) string {
	if r == nil {
		return "anonymous"
	}
	if subjectID, ok := authctx.SubjectID(r.Context()); ok && subjectID != "" {
		return "subject:" + subjectID
	}
	if c != nil && c.cfg.HTTPClientIP != nil {
		if ipKey := strings.TrimSpace(c.cfg.HTTPClientIP(r)); ipKey != "" {
			return normalizeIPTenantKey(ipKey)
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return normalizeIPTenantKey(host)
	}
	if raw := strings.TrimSpace(r.RemoteAddr); raw != "" {
		return normalizeIPTenantKey(raw)
	}
	return "anonymous"
}
