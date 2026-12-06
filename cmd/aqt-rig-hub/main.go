// Command aqt-rig-hub is the server machines report their aqt-rig status to.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aquitano/aqt-rig/internal/hub"
	"github.com/Aquitano/aqt-rig/internal/rigts"
)

var version = "dev"

func main() {
	// The hub builds the config repo's rig.ts in a child process of its own, as aqt-rig does.
	if code, child := rigts.Child(os.Args[1:], os.Stdout, os.Stderr); child {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := hub.Main(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, version)
	stop()
	os.Exit(code)
}
