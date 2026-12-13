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
	defer stop()

	app := cli.NewDefaultApp()
	os.Exit(app.Run(ctx, os.Args[1:]))
}
