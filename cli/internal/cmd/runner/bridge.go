package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
)

const runnerBridgeLongTimeout = 10 * time.Minute

func longTimeoutBridgeClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{Timeout: runnerBridgeLongTimeout}
	}
	if base.Timeout == 0 || base.Timeout >= runnerBridgeLongTimeout {
		return base
	}
	cloned := *base
	cloned.Timeout = runnerBridgeLongTimeout
	return &cloned
}

func newRunnerBridgeMux(client *http.Client, baseURL, runToken string, masker *secretmask.Masker) *http.ServeMux {
	longClient := longTimeoutBridgeClient(client)
	mux := http.NewServeMux()
	mux.HandleFunc("/codeintel", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, longClient, baseURL+"/automation-codeintel"+querySuffix(r), runToken)
	})
	mux.HandleFunc("/artifacts", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, longClient, baseURL+"/automation-artifacts"+querySuffix(r), runToken)
	})
	mux.HandleFunc("/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/artifacts/")
		proxyRunnerBridge(w, r, longClient, baseURL+"/automation-artifacts/"+name+querySuffix(r), runToken)
	})
	mux.HandleFunc("/cache/plan", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, client, baseURL+"/automation-cache/plan", runToken)
	})
	mux.HandleFunc("/cache", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, longClient, baseURL+"/automation-cache"+querySuffix(r), runToken)
	})
	mux.HandleFunc("/gs/", func(w http.ResponseWriter, r *http.Request) {
		methodMap := map[string]string{
			"/gs/output/set":      "SetRunOutput",
			"/gs/details-url/set": "SetRunDetailsUrl",
			"/gs/state/get":       "GetRunState",
			"/gs/state/set":       "SetRunState",
			"/gs/check/create":    "CreateCheck",
			"/gs/check/update":    "UpdateCheck",
		}
		rpcMethod := methodMap[r.URL.Path]
		if rpcMethod == "" {
			http.Error(w, "unknown bridge endpoint", http.StatusNotFound)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if payload == nil {
			payload = map[string]any{}
		}
		if rpcMethod == "SetRunOutput" {
			if val, ok := payload["value"].(string); ok {
				payload["value"] = masker.Mask(val)
			}
		}
		payload["runToken"] = runToken
		respBytes, err := callRunnerRPCWithResponse(r.Context(), client, baseURL, rpcMethod, payload)
		if err != nil {
			http.Error(w, masker.Mask(err.Error()), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(bytes.TrimSpace(respBytes)) == 0 {
			respBytes = []byte(`{"ok":true}`)
		}
		_, _ = w.Write(respBytes)
	})
	return mux
}

func startRunnerBridge(client *http.Client, baseURL, runToken string, masker *secretmask.Masker) (*http.Server, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	srv := &http.Server{Handler: newRunnerBridgeMux(client, baseURL, runToken, masker)}
	go func() { _ = srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String(), nil
}

// startRunnerBridgeForContainer starts a per-job bridge reachable from inside
// a self-hosted runner container. In host-network mode it binds strictly to
// 127.0.0.1; on bridge networks it requires a 256-bit random path prefix
// compared in constant time so other local processes or containers cannot
// invoke the job's bridge without the secret URL.
func startRunnerBridgeForContainer(
	client *http.Client,
	baseURL, runToken string,
	masker *secretmask.Masker,
	containerHost string,
	useHostLoopback bool,
) (*http.Server, string, string, error) {
	if useHostLoopback {
		srv, url, err := startRunnerBridge(client, baseURL, runToken, masker)
		return srv, url, "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, "", "", fmt.Errorf("generate container bridge token: %w", err)
	}
	secret := hex.EncodeToString(raw[:])
	prefix := "/b/" + secret

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return nil, "", "", err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, "", "", fmt.Errorf("unexpected bridge listener address %q", ln.Addr().String())
	}
	host := strings.TrimSpace(containerHost)
	if host == "" {
		host = "host.docker.internal"
	}

	mux := newRunnerBridgeMux(client, baseURL, runToken, masker)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if len(p) <= len(prefix) || p[len(prefix)] != '/' ||
			subtle.ConstantTimeCompare([]byte(p[:len(prefix)]), []byte(prefix)) != 1 {
			http.NotFound(w, r)
			return
		}
		clone := r.Clone(r.Context())
		u := *r.URL
		u.Path = p[len(prefix):]
		u.RawPath = ""
		clone.URL = &u
		mux.ServeHTTP(w, clone)
	})

	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	bridgeURL := fmt.Sprintf("http://%s:%d%s", host, tcpAddr.Port, prefix)
	return srv, bridgeURL, secret, nil
}

func querySuffix(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

func proxyRunnerBridge(w http.ResponseWriter, r *http.Request, client *http.Client, targetURL, runToken string) {
	const maxBridgeBodyBytes = 128 << 20
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBridgeBodyBytes))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var resp *http.Response
	backoffs := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second}
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		req.Header.Set("Authorization", "Bearer "+runToken)
		if ct := r.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err = client.Do(req)
		if err == nil && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
			break
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if attempt == len(backoffs) || r.Context().Err() != nil {
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		select {
		case <-r.Context().Done():
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			http.Error(w, r.Context().Err().Error(), http.StatusBadGateway)
			return
		case <-time.After(backoffs[attempt]):
		}
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "X-Artifact-SHA256", "X-Cache-Hit", "X-Cache-Key"} {
		if val := resp.Header.Get(h); val != "" {
			w.Header().Set(h, val)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func callRunnerRPC(ctx context.Context, client *http.Client, baseURL, method string, payload map[string]any) error {
	_, err := callRunnerRPCWithResponse(ctx, client, baseURL, method, payload)
	return err
}

func callRunnerRPCWithResponse(ctx context.Context, client *http.Client, baseURL, method string, payload map[string]any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/gitslice.core.v1.AutomationRunService/"+method, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return respBody, nil
			}
			lastErr = fmt.Errorf("%s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(respBody)))
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
				return nil, lastErr
			}
		} else {
			lastErr = err
		}
		if attempt == len(backoffs) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(backoffs[attempt]):
		}
	}
	return nil, lastErr
}
