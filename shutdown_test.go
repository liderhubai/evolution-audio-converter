package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// startServe sobe o serve com um handler que demora `work` e manda uma
// requisição. Cancela o ctx (o "SIGTERM") com a requisição em andamento.
func startServe(t *testing.T, work, timeout time.Duration) (status chan int, served chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	started := make(chan struct{})
	srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-time.After(work):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	})}

	ctx, cancel := context.WithCancel(context.Background())
	served = make(chan error, 1)
	go func() { served <- serve(ctx, srv, timeout) }()

	status = make(chan int, 1)
	go func() {
		var resp *http.Response
		var err error
		for i := 0; i < 50; i++ { // espera o listener subir
			resp, err = http.Get("http://" + addr)
			if err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("a requisição não chegou ao servidor")
	}
	cancel()
	return status, served
}

func TestServe_WaitsForRequestInProgress(t *testing.T) {
	status, served := startServe(t, 300*time.Millisecond, 5*time.Second)

	if got := <-status; got != http.StatusOK {
		t.Fatalf("requisição em andamento: status = %d, quer 200", got)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func TestServe_ClosesAfterTimeout(t *testing.T) {
	start := time.Now()
	status, served := startServe(t, time.Minute, 200*time.Millisecond)

	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("serve levou %s, deveria parar perto do prazo", elapsed)
	}
	if got := <-status; got == http.StatusOK {
		t.Fatal("requisição além do prazo não deveria terminar com 200")
	}
}
