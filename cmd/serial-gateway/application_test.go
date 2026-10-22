package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestApplicationReadyAndCancellation(t *testing.T) {
	t.Chdir(t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("gateway: {http_port: %d}\nports: []\n", port)), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runApplication(ctx, func() { close(ready) }, path, 0) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop timed out")
	}
	ln, err = net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("listener not closed: %v", err)
	}
	ln.Close()
}

func TestApplicationBindFailureDoesNotReportReady(t *testing.T) {
	t.Chdir(t.TempDir())
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ready := false
	err = runApplication(context.Background(), func() { ready = true }, filepath.Join(t.TempDir(), "missing.yaml"), ln.Addr().(*net.TCPAddr).Port)
	if err == nil || ready {
		t.Fatalf("bind failure accepted: err=%v ready=%v", err, ready)
	}
}
