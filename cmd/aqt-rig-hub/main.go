// Command aqt-rig-hub is the server machines report their aqt-rig status to.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aquitano/aqt-rig/internal/hub"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := hub.Main(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, version)
	stop()
	os.Exit(code)
}
