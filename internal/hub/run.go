package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Main runs the hub until ctx ends, or, with the argument healthcheck, asks a running hub on this
// machine whether it answers. It returns the exit code.
func Main(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, version string) int {
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "healthcheck":
		return healthcheck(ctx, getenv, stderr)
	case len(args) == 1 && (args[0] == "--version" || args[0] == "version"):
		fmt.Fprintln(stdout, "aqt-rig-hub "+version)
		return 0
	default:
		fmt.Fprintln(stderr, "usage: aqt-rig-hub [healthcheck | --version]; the AQT_RIG_HUB_* variables configure it")
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	cfg, err := LoadConfig(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "aqt-rig-hub cannot start:\n%v\n", err)
		return 2
	}
	srv, err := NewServer(cfg, Options{Log: log, Version: version})
	if err != nil {
		fmt.Fprintf(stderr, "aqt-rig-hub cannot start: %v\n", err)
		return 1
	}
	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		fmt.Fprintf(stderr, "aqt-rig-hub cannot listen on %s: %v\n", cfg.Addr, err)
		return 1
	}
	log.Info("aqt-rig hub listening", "addr", ln.Addr().String(), "public_url", cfg.PublicURL, "version", version)
	log.Info("a private config repo needs this deploy key, read-only", "key", srv.profiles.PublicKey)
	// The first Add machine form then finds the profiles read.
	go srv.profiles.current(ctx)
	done := make(chan error, 1)
	go func() { done <- httpServer.Serve(ln) }()
	select {
	case err := <-done:
		fmt.Fprintf(stderr, "aqt-rig-hub stopped: %v\n", err)
		return 1
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "aqt-rig-hub did not stop cleanly: %v\n", err)
		return 1
	}
	return 0
}

func healthcheck(ctx context.Context, getenv func(string) string, stderr io.Writer) int {
	addr := getenv("AQT_RIG_HUB_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintf(stderr, "AQT_RIG_HUB_ADDR %q has no port: %v\n", addr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", nil)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "the hub answered %s\n", resp.Status)
		return 1
	}
	return 0
}
