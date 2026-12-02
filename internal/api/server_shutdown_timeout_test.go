package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	shutdownStreamFirst = "data: first\n\n"
	shutdownStreamLast  = "data: [DONE]\n\n"
)

func TestServerStop_ShutdownTimeout(t *testing.T) {
	for _, tc := range []struct {
		name         string
		drainSeconds int
		callerBudget time.Duration
		minDuration  time.Duration
		maxDuration  time.Duration
		completes    bool
	}{
		{name: "drains an active stream", drainSeconds: 5, callerBudget: 7 * time.Second, maxDuration: 5 * time.Second, completes: true},
		{name: "zero closes immediately", callerBudget: 7 * time.Second, maxDuration: 2 * time.Second},
		{name: "closes at the configured timeout", drainSeconds: 1, callerBudget: 7 * time.Second, minDuration: time.Second, maxDuration: 3 * time.Second},
		{name: "honors an earlier caller deadline", drainSeconds: 5, callerBudget: time.Second, minDuration: time.Second, maxDuration: 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, release, stop := startShutdownStreamServer(t, tc.drainSeconds)
			client := &http.Client{Timeout: 8 * time.Second}
			resp, errGet := client.Get("http://" + addr + "/shutdown-test-stream")
			if errGet != nil {
				t.Fatal(errGet)
			}
			t.Cleanup(func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Error(errClose)
				}
				client.CloseIdleConnections()
			})

			body := bufio.NewReader(resp.Body)
			first := make([]byte, len(shutdownStreamFirst))
			if _, errRead := io.ReadFull(body, first); resp.StatusCode != http.StatusOK || errRead != nil || string(first) != shutdownStreamFirst {
				t.Fatalf("stream start: status=%d chunk=%q err=%v", resp.StatusCode, first, errRead)
			}

			stopStarted := time.Now()
			stopCtx, cancel := context.WithTimeout(context.Background(), tc.callerBudget)
			defer cancel()
			stopOverdue := time.NewTimer(tc.maxDuration)
			defer stopOverdue.Stop()
			stopped := make(chan error, 1)
			go func() { stopped <- stop(stopCtx) }()
			waitForListenerToRefuseConnections(t, addr)

			if tc.completes {
				close(release)
				rest, errRead := io.ReadAll(body)
				if errRead != nil || string(rest) != shutdownStreamLast {
					t.Fatalf("stream was cut during drain: remaining=%q err=%v", rest, errRead)
				}
			}

			select {
			case errStop := <-stopped:
				if errStop != nil {
					t.Fatal(errStop)
				}
				if duration := time.Since(stopStarted); duration < tc.minDuration {
					t.Fatalf("shutdown returned in %v, before the %v drain ended", duration, tc.minDuration)
				}
			case <-stopOverdue.C:
				t.Fatalf("shutdown did not return within %v", tc.maxDuration)
			}

			if !tc.completes {
				if rest, errRead := io.ReadAll(body); len(rest) != 0 || !errors.Is(errRead, io.ErrUnexpectedEOF) {
					t.Fatalf("expected an interrupted stream: remaining=%q err=%v", rest, errRead)
				}
			}
		})
	}
}

func startShutdownStreamServer(t *testing.T, drainSeconds int) (string, chan struct{}, func(context.Context) error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg, errParse := config.ParseConfigBytes([]byte(fmt.Sprintf("server:\n  host: 127.0.0.1\n  shutdown-timeout: %d\n", drainSeconds)))
	if errParse != nil {
		t.Fatal(errParse)
	}
	cfg.Port = 0
	server := NewServer(cfg, nil, nil, "")
	release := make(chan struct{})
	server.engine.GET("/shutdown-test-stream", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		if _, errWrite := io.WriteString(c.Writer, shutdownStreamFirst); errWrite != nil {
			return
		}
		c.Writer.Flush()
		select {
		case <-release:
			if _, errWrite := io.WriteString(c.Writer, shutdownStreamLast); errWrite != nil {
				return
			}
			c.Writer.Flush()
		case <-c.Request.Context().Done():
		}
	})

	started := make(chan error, 1)
	go func() { started <- server.Start() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if errStop := server.Stop(ctx); errStop != nil {
			t.Error(errStop)
		}
	})

	// The real server binds port zero, so no other process can race to claim it.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		server.listenerMu.Lock()
		listener := server.muxBaseListener
		server.listenerMu.Unlock()
		if listener != nil {
			return listener.Addr().String(), release, server.Stop
		}
		select {
		case errStart := <-started:
			t.Fatalf("server exited before binding a listener: %v", errStart)
		case <-deadline.C:
			t.Fatal("server did not bind a listener")
		case <-ticker.C:
		}
	}
}

func waitForListenerToRefuseConnections(t *testing.T, addr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	dialer := net.Dialer{}
	for {
		conn, errDial := dialer.DialContext(ctx, "tcp", addr)
		if errDial != nil && ctx.Err() == nil {
			return
		}
		if conn != nil {
			if errClose := conn.Close(); errClose != nil {
				t.Fatal(errClose)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("new TCP connections were not refused: %v", errDial)
		case <-ticker.C:
		}
	}
}

// shutdownTestFixture bundles a test server whose /slow handler blocks until
// release is closed (or the request context is canceled), mirroring the existing
// violent shutdown test setup while remaining deterministic.
type shutdownTestFixture struct {
	server      *Server
	addr        string
	reqStarted  <-chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (fx *shutdownTestFixture) releaseHandler() {
	fx.releaseOnce.Do(func() { close(fx.release) })
}

func newShutdownTestServer(t *testing.T) *shutdownTestFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to close probe listener: %v", errClose)
	}
	addr := ln.Addr().String()

	cfg := &config.Config{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port}
	server := NewServer(cfg, nil, nil, "")

	release := make(chan struct{})
	reqStarted := make(chan struct{})
	engine := gin.New()
	engine.GET("/slow", func(c *gin.Context) {
		close(reqStarted)
		select {
		case <-release:
		case <-c.Request.Context().Done():
		}
		c.String(http.StatusOK, "ok")
	})
	engine.GET("/fast", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	server.server.Handler = engine

	serveLn, errListen := net.Listen("tcp", addr)
	if errListen != nil {
		t.Fatalf("failed to re-listen on %s: %v", addr, errListen)
	}
	go func() {
		_ = server.server.Serve(serveLn)
	}()
	fx := &shutdownTestFixture{
		server:     server,
		addr:       addr,
		reqStarted: reqStarted,
		release:    release,
	}
	t.Cleanup(func() {
		fx.releaseHandler()
		_ = server.server.Close()
		_ = serveLn.Close()
	})

	return fx
}

// startSlowRequest issues a GET /slow and reports the terminal outcome:
// the error is nil only when the handler completed and a 200 body was read.
func startSlowRequest(t *testing.T, addr string) chan error {
	t.Helper()
	reqDone := make(chan error, 1)
	go func() {
		resp, errGet := http.Get("http://" + addr + "/slow")
		if errGet != nil {
			reqDone <- errGet
			return
		}
		defer func() {
			if errCloseBody := resp.Body.Close(); errCloseBody != nil {
				t.Logf("response body close error: %v", errCloseBody)
			}
		}()
		if _, errRead := io.ReadAll(resp.Body); errRead != nil {
			reqDone <- errRead
			return
		}
		if resp.StatusCode != http.StatusOK {
			reqDone <- errUnexpectedStatus(resp.StatusCode)
			return
		}
		reqDone <- nil
	}()
	return reqDone
}

type errUnexpectedStatus int

func (e errUnexpectedStatus) Error() string { return "unexpected status" }

// TestServerStop_ShutdownTimeoutDrainsInFlightRequests verifies that a positive
// server.shutdown-timeout lets an in-flight request complete before the process
// exits, instead of being cut immediately.
func TestServerStop_ShutdownTimeoutDrainsInFlightRequests(t *testing.T) {
	fx := newShutdownTestServer(t)

	// Opt in to a 5-second drain budget.
	fx.server.getConfig().ShutdownTimeoutSeconds = 5

	reqDone := startSlowRequest(t, fx.addr)
	<-fx.reqStarted

	// Release the handler shortly after Stop begins: it must still be allowed to
	// answer because the drain keeps the connection alive.
	go func() {
		time.Sleep(150 * time.Millisecond)
		fx.releaseHandler()
	}()

	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if errStop := fx.server.Stop(stopCtx); errStop != nil {
		t.Fatalf("server.Stop error = %v, want nil", errStop)
	}

	select {
	case errReq := <-reqDone:
		if errReq != nil {
			t.Fatalf("in-flight request failed during graceful drain: %v", errReq)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not complete within the drain budget")
	}
}

// TestServerStop_ShutdownTimeoutFallsBackToClose verifies that an in-flight
// request outliving the configured drain budget is force-closed, and that Stop
// returns within that budget rather than the caller's more generous deadline.
func TestServerStop_ShutdownTimeoutFallsBackToClose(t *testing.T) {
	fx := newShutdownTestServer(t)

	fx.server.getConfig().ShutdownTimeoutSeconds = 1

	reqDone := startSlowRequest(t, fx.addr)
	<-fx.reqStarted

	// Caller deadline is 60s, far beyond the 1s configured budget: Stop must be
	// bounded by the configured value, not the parent context.
	stopCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stopStart := time.Now()
	errStop := fx.server.Stop(stopCtx)
	stopDuration := time.Since(stopStart)

	if errStop != nil {
		t.Fatalf("server.Stop error = %v, want nil", errStop)
	}
	if stopDuration >= 10*time.Second {
		t.Fatalf("server.Stop took %v, want bounded shutdown (~1s)", stopDuration)
	}
	if stopDuration < 500*time.Millisecond {
		t.Fatalf("server.Stop returned in %v, faster than the 1s drain budget", stopDuration)
	}

	// The request outlived the drain budget and must have been force-closed.
	select {
	case errReq := <-reqDone:
		if errReq == nil {
			t.Fatal("in-flight request completed after the drain budget expired; force Close did not interrupt it")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request was not interrupted after the drain budget expired")
	}
}

// TestServerStop_ShutdownTimeoutTighterParentCtx verifies that a caller context
// tighter than the configured budget still wins, ending the drain early.
func TestServerStop_ShutdownTimeoutTighterParentCtx(t *testing.T) {
	fx := newShutdownTestServer(t)

	fx.server.getConfig().ShutdownTimeoutSeconds = 30

	reqDone := startSlowRequest(t, fx.addr)
	<-fx.reqStarted

	stopCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	stopStart := time.Now()
	errStop := fx.server.Stop(stopCtx)
	stopDuration := time.Since(stopStart)

	if errStop != nil {
		t.Fatalf("server.Stop error = %v, want nil", errStop)
	}
	if stopDuration >= 10*time.Second {
		t.Fatalf("server.Stop took %v, want ~500ms bounded by parent ctx", stopDuration)
	}

	select {
	case errReq := <-reqDone:
		if errReq == nil {
			t.Fatal("in-flight request completed despite the tighter parent deadline")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request was not interrupted after the parent deadline")
	}
}

// TestServerStop_ShutdownTimeoutZeroKeepsImmediateClose verifies that the default
// value 0 keeps today's immediate-close behavior even when the caller supplies a
// generous context deadline.
func TestServerStop_ShutdownTimeoutZeroKeepsImmediateClose(t *testing.T) {
	fx := newShutdownTestServer(t)

	// Default: ShutdownTimeoutSeconds stays 0.
	reqDone := startSlowRequest(t, fx.addr)
	<-fx.reqStarted

	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopStart := time.Now()
	errStop := fx.server.Stop(stopCtx)
	stopDuration := time.Since(stopStart)

	if errStop != nil {
		t.Fatalf("server.Stop error = %v, want nil", errStop)
	}
	if stopDuration >= time.Second {
		t.Fatalf("server.Stop took %v, want immediate close (<1s)", stopDuration)
	}

	select {
	case errReq := <-reqDone:
		if errReq == nil {
			t.Fatal("expected in-flight request to be interrupted immediately, but it completed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request to be interrupted")
	}
}
