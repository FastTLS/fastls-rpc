package testprocess

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadinessProbeDoesNotLeaveConnectionsDuringShutdown(t *testing.T) {
	// A probe whose body has not arrived can race the next request's dial
	// against a connection becoming reusable. Keep the losing dial visible
	// to the server, just as a slow dial completion on a loaded runner does.
	healthBody, dialReturn := make(chan struct{}), make(chan struct{})
	var releaseHealth, releaseDial sync.Once
	unblockHealth := func() { releaseHealth.Do(func() { close(healthBody) }) }
	unblockDial := func() { releaseDial.Do(func() { close(dialReturn) }) }
	defer unblockHealth()
	defer unblockDial()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-healthBody:
			case <-r.Context().Done():
			}
		}
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	var dials atomic.Int32
	secondDial := make(chan struct{})
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil && dials.Add(1) == 2 {
			close(secondDial)
			select {
			case <-dialReturn:
			case <-ctx.Done():
				conn.Close()
				return nil, ctx.Err()
			}
		}
		return conn, err
	}}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = previous; transport.CloseIdleConnections() }()
	WaitForHTTPStatus(t, server.URL+"/health", http.StatusOK, nil)
	gotConn, requestDone := make(chan struct{}), make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { close(gotConn) }})
	go func() {
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/work", nil)
		response, err := http.DefaultClient.Do(req)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-secondDial:
		unblockHealth()
	case <-gotConn:
	case <-ctx.Done():
		t.Fatal("next request did not start")
	}
	select {
	case <-gotConn:
	case <-ctx.Done():
		t.Fatal("next request did not acquire a connection")
	}
	unblockDial()
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	shutdown, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer stop()
	if err := server.Config.Shutdown(shutdown); err != nil {
		t.Fatalf("probe left an unused connection blocking graceful shutdown: %v", err)
	}
}
