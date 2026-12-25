package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
)

func TestWatchdogEphemeralPort(t *testing.T) {
	const listen = "127.0.0.1:0"
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})

	addr := serverAddress(listen, ln.Addr().(*net.TCPAddr))
	if addr != ln.Addr().String() {
		t.Fatalf("got address %q, want %q", addr, ln.Addr())
	}
	if err := watchdogOnce(context.Background(), &http.Client{}, "http://"+addr+"/healthz"); err != nil {
		t.Fatal(err)
	}
}
