package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestAirPlayFailoverAfterFiveFailuresAndFailback(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	var primaryUp atomic.Bool
	var primaryAttempts atomic.Int32
	var primaryConnected atomic.Bool
	var backupConnected atomic.Bool

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if !primaryUp.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if r.URL.Path == "/ws/device" {
			primaryAttempts.Add(1)
			if !primaryUp.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			primaryConnected.Store(true)
			defer func() {
				primaryConnected.Store(false)
				_ = ws.Close()
			}()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/device" {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			backupConnected.Store(true)
			defer func() {
				backupConnected.Store(false)
				_ = ws.Close()
			}()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backupSrv.Close()

	cli := &AirPlayClient{
		serverURL:            primarySrv.URL,
		backupServerURL:      backupSrv.URL,
		deviceID:             "homepod",
		deviceName:           "Main Bedroom",
		status:               "idle",
		primaryFailThreshold: 5,
		primaryRetryInterval: 15 * time.Millisecond,
		primaryProbeInterval: 50 * time.Millisecond,
		backupRetryInterval:  15 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cli.runLoop(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if backupConnected.Load() && cli.activeServerURL() == backupSrv.URL {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !backupConnected.Load() || cli.activeServerURL() != backupSrv.URL {
		t.Fatalf("expected failover to backup %s (active=%s)", backupSrv.URL, cli.activeServerURL())
	}
	if got := primaryAttempts.Load(); got != 5 {
		t.Fatalf("expected exactly 5 primary attempts before failover, got %d", got)
	}

	primaryUp.Store(true)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if primaryConnected.Load() && cli.activeServerURL() == primarySrv.URL {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !primaryConnected.Load() || cli.activeServerURL() != primarySrv.URL {
		t.Fatalf("expected immediate failback to primary %s (active=%s)", primarySrv.URL, cli.activeServerURL())
	}
}
