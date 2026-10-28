package main

import (
	"fmt"
	"os"

	"github.com/estonshi/aperture-glados/internal/potat"
)

// version 发布时用 -ldflags "-X main.version=..." 注入。
var version = "0.0.0-dev"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "version":
		fmt.Printf("glados %s (potatos %s)\n", version, potat.PotatosVersion())
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: glados version")
	os.Exit(2)
}
