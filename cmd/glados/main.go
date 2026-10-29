package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/estonshi/aperture-glados/internal/cli"
	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// version 发布时用 -ldflags "-X main.version=..." 注入。
var version = "0.0.0-dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("glados %s (potatos %s)\n", version, potat.PotatosVersion())
		return
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, err := parseArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		usage(stderr)
		return 2
	}
	switch {
	case o.help:
		usage(stdout)
		return 0
	case o.version:
		fmt.Fprintf(stdout, "glados %s (potatos %s)\n", version, potat.PotatosVersion())
		return 0
	}
	cfg, err := config.Load(o.flags, os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return cli.Run(ctx, cfg, o.run, stdin, stdout, stderr)
}
