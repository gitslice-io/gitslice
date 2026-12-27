package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"google.golang.org/grpc"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
)

// HTTP server deadlines. The Connect HTTP API carries small, fast requests, so
// all four deadlines are bounded. The Git smart-HTTP server can stream large,
// slow clone/fetch/push bodies, so only the header-read and idle deadlines are
// set (a body read/write deadline would abort legitimate large transfers).
const (
	gatewayReadHeaderTimeout = 10 * time.Second
	gatewayReadTimeout       = 30 * time.Second
	gatewayWriteTimeout      = 60 * time.Second
	gatewayIdleTimeout       = 120 * time.Second

	// serverShutdownTimeout bounds how long graceful HTTP drain waits before the
	// gRPC server is force-stopped; long-lived daemon Connect streams never go
	// idle on their own.
	serverShutdownTimeout = 5 * time.Second

	gitReadHeaderTimeout = 10 * time.Second
	gitIdleTimeout       = 120 * time.Second
)

func (a *App) initListeners(gatewayMux, gitHandler http.Handler) error {
	lis, err := net.Listen("tcp", a.cfg.Network.GRPCAddr)
	if err != nil {
		return err
	}
	a.combinedLis = lis
	a.combinedServer = &http.Server{
		Handler:           newCombinedServerHandler(a.grpcServer, gatewayMux, a.gate),
		ReadHeaderTimeout: gatewayReadHeaderTimeout,
		IdleTimeout:       gatewayIdleTimeout,
	}

	if a.cfg.Network.HTTPAddr != "" {
		gatewayLis, err := net.Listen("tcp", a.cfg.Network.HTTPAddr)
		if err != nil {
			return err
		}
		a.gatewayLis = gatewayLis
		a.gatewayServer = &http.Server{
			Handler:           a.gate.Middleware(gatewayMux),
			ReadHeaderTimeout: gatewayReadHeaderTimeout,
			ReadTimeout:       gatewayReadTimeout,
			WriteTimeout:      gatewayWriteTimeout,
			IdleTimeout:       gatewayIdleTimeout,
		}
	}
	if a.cfg.Network.GitHTTPAddr != "" {
		gitHTTPLis, err := net.Listen("tcp", a.cfg.Network.GitHTTPAddr)
		if err != nil {
			return err
		}
		a.gitHTTPLis = gitHTTPLis
		a.gitHTTPServer = &http.Server{
			Handler: a.gate.Middleware(gitHandler),
			// Git clone/fetch/push transfers can be large and slow, so only the
			// header-read deadline (slowloris protection) and the idle-keepalive
			// deadline are bounded here; body read/write are left to the request
			// context and the body-size cap in the handler.
			ReadHeaderTimeout: gitReadHeaderTimeout,
			IdleTimeout:       gitIdleTimeout,
		}
	}
	return nil
}

// Serve runs the network servers until ctx is cancelled or a listener fails,
// then performs a graceful Shutdown before returning.
func (a *App) Serve(ctx context.Context) error {
	errCh := make(chan error, 3)
	go func() {
		slog.Info("gitslice server listening", "grpc_addr", a.combinedLis.Addr().String())
		errCh <- a.combinedServer.Serve(a.combinedLis)
	}()
	if a.gatewayServer != nil {
		go func() {
			slog.Info("gitslice http gateway listening", "http_addr", a.gatewayLis.Addr().String())
			errCh <- a.gatewayServer.Serve(a.gatewayLis)
		}()
	}
	if a.gitHTTPServer != nil {
		go func() {
			slog.Info("gitslice git http listening", "git_http_addr", a.gitHTTPLis.Addr().String())
			errCh <- a.gitHTTPServer.Serve(a.gitHTTPLis)
		}()
	}

	select {
	case <-ctx.Done():
		a.Shutdown()
		return ctx.Err()
	case err := <-errCh:
		a.Shutdown()
		if errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

var errServerDraining = errors.New("server is draining")

const (
	readyzPingTimeout = 2 * time.Second
	readyzCacheTTL    = time.Second
)

func (a *App) checkReady(ctx context.Context) error {
	if a.draining.Load() {
		return errServerDraining
	}
	if !a.cfg.Cluster.ReadyzCheckDB || a.infra == nil || a.infra.db == nil {
		return nil
	}
	a.readyMu.Lock()
	if !a.lastReadyOKAt.IsZero() && time.Since(a.lastReadyOKAt) < readyzCacheTTL {
		a.readyMu.Unlock()
		return nil
	}
	a.readyMu.Unlock()

	pingCtx, cancel := context.WithTimeout(ctx, readyzPingTimeout)
	defer cancel()
	if err := a.infra.db.PingContext(pingCtx); err != nil {
		slog.Warn("readiness db ping failed", "error", err)
		return err
	}
	a.readyMu.Lock()
	a.lastReadyOKAt = time.Now()
	a.readyMu.Unlock()
	return nil
}

// Shutdown drains HTTP/gRPC servers, cancels background workers, and waits for
// every worker goroutine to exit before returning.
func (a *App) Shutdown() {
	a.shutdownOnce.Do(func() {
		a.draining.Store(true)
		if a.healthServer != nil {
			a.healthServer.SetServingStatus("", healthv1.HealthCheckResponse_NOT_SERVING)
		}
		if delay := a.cfg.Cluster.ShutdownDrainDelay; delay > 0 {
			slog.Info("gitslice server draining before closing listeners", "delay", delay)
			time.Sleep(delay)
		}
		// Bound the HTTP drain: long-lived AgentService.Connect streams would
		// otherwise keep the combined server from ever going idle.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.shutdownTimeout())
		defer cancel()
		if a.combinedServer != nil {
			_ = a.combinedServer.Shutdown(shutdownCtx)
		}
		// gRPC is multiplexed over HTTP via grpcServer.ServeHTTP; that
		// serverHandlerTransport does not implement Drain(), so GracefulStop()
		// panics whenever a server stream is still open at shutdown (as the
		// daemon Connect stream always is). Stop() closes the handler
		// transports without draining, which is correct here because
		// combinedServer.Shutdown already drained in-flight HTTP/gRPC requests.
		if a.grpcServer != nil {
			a.grpcServer.Stop()
		}
		if a.gatewayServer != nil {
			_ = a.gatewayServer.Shutdown(shutdownCtx)
		}
		if a.gitHTTPServer != nil {
			_ = a.gitHTTPServer.Shutdown(shutdownCtx)
		}
		if a.handlers != nil {
			_ = a.handlers.Close(shutdownCtx)
		}
		if a.workerCancel != nil {
			a.workerCancel()
		}
		a.workers.Wait()
		if a.dispatcher != nil {
			_ = a.dispatcher.Close(shutdownCtx)
		}
		if a.derivedMgr != nil {
			a.derivedMgr.Close()
		}
	})
}

// Close shuts down servers and workers, closes any unstarted listeners, flushes
// analytics, and closes the database pool.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.Shutdown()
		if a.combinedLis != nil {
			_ = a.combinedLis.Close()
		}
		if a.gatewayLis != nil {
			_ = a.gatewayLis.Close()
		}
		if a.gitHTTPLis != nil {
			_ = a.gitHTTPLis.Close()
		}
		if a.tracker != nil {
			if err := a.tracker.Close(); err != nil {
				slog.Warn("failed to close analytics client", "error", err)
			}
		}
		if a.searchSvc != nil {
			a.searchSvc.Close()
		}
		if a.busCloser != nil {
			if err := a.busCloser.Close(); err != nil {
				slog.Warn("failed to close cluster bus", "error", err)
			}
		}
		if a.infra != nil {
			if err := a.infra.Close(); err != nil {
				slog.Warn("failed to close database", "error", err)
			}
		}
	})
}
