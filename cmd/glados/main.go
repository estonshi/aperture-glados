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
	"github.com/estonshi/aperture-glados/internal/protocol/glados"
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
	if len(args) > 0 && args[0] == "mcp" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return runMCP(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 {
		switch args[0] {
		case "plugin", "plugins":
			return runPlugin(args[1:], stdout, stderr)
		case "agents", "skills":
			return runExtensions(args[0], args[1:], stdout, stderr)
		}
	}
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if o.serve { // 配置在 session/open 时才齐，这里不先 Load
		if err := glados.Serve(ctx, stdin, stdout, glados.Options{Base: o.flags, Getenv: os.Getenv, Version: version}); err != nil {
			fmt.Fprintln(stderr, "glados:", err)
			return 1
		}
		return 0
	}
	cfg, err := config.Load(o.flags, os.Getenv)
	if err == nil {
		err = cfg.CheckModel()
	}
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}
	return cli.Run(ctx, cfg, o.run, stdin, stdout, stderr)
}
