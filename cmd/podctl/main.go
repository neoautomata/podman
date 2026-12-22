// Command podctl manages rootless Podman Quadlet stacks across dedicated Linux users.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/podctl/podctl/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	// Restore default signal handling after the first signal so a second signal terminates immediately.
	go func() {
		<-ctx.Done()
		stop()
	}()

	app := cli.NewDefaultApp()
	code := app.Run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
