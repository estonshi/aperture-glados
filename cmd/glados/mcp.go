package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// mcpShared 是 glados mcp 也认的通用参数：找配置要知道目录和要不要读 Claude 的。
var mcpShared = []string{"--cwd", "--config-dir", "--claude-code-policy", "--mcp-config", "--strict-mcp-config", "--plugin-dir"}

// runMCP 是 glados mcp login / logout / list，输出照 claude mcp 的说法，App 现在就是按这些话解析的（dev-docs/reminders.md 第 18 条）。
func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: glados mcp list | get <name> | add [options] <name> <command or url> [args…] | add-json <name> <json> | remove <name> | login <name> [--url <url>] [--transport http] [--header \"K: V\"] [--client-id <id>] [--callback-port <port>] | logout <name>")
		return 2
	}
	sub, rest := args[0], args[1:]
	if code := runMCPManage(ctx, sub, rest, stdout, stderr); code >= 0 {
		return code
	}
	o := &options{}
	login := config.MCPServer{Type: "http", Scope: "dynamic"}
	var oauth config.MCPOAuth
	var positional []string
	for i := 0; i < len(rest); i++ {
		name, inline, hasInline := strings.Cut(rest[i], "=")
		val := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(rest) {
				return "", fmt.Errorf("option %s needs a value", name)
			}
			i++
			return rest[i], nil
		}
		var err error
		switch {
		case !strings.HasPrefix(name, "-"):
			positional = append(positional, rest[i])
		case name == "--url":
			login.URL, err = val()
		case name == "--transport":
			login.Type, err = val()
		case name == "--header":
			var h string
			if h, err = val(); err == nil {
				k, v, ok := strings.Cut(h, ":")
				if !ok {
					err = fmt.Errorf("--header %q is not \"Name: value\"", h)
				} else {
					if login.Headers == nil {
						login.Headers = map[string]string{}
					}
					login.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
		case name == "--client-id":
			oauth.ClientID, err = val()
		case name == "--callback-port":
			var p string
			if p, err = val(); err == nil {
				oauth.CallbackPort, err = strconv.Atoi(p)
			}
		case slices.Contains(mcpShared, name):
			spec := findSpec(name)
			var vals []string
			if spec.kind != boolArg {
				var v string
				v, err = val()
				vals = []string{v}
			}
			if err == nil {
				err = spec.set(o, vals)
			}
		default:
			err = fmt.Errorf("unknown option %s", name)
		}
		if err != nil {
			fmt.Fprintln(stderr, "glados:", err)
			return 2
		}
	}
	cfg, err := config.Load(o.flags, os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}
	switch sub {
	case "list":
		list, err := potat.MCPList(ctx, cfg)
		if err != nil {
			fmt.Fprintln(stderr, "glados:", err)
			return 1
		}
		if len(list) == 0 {
			fmt.Fprintln(stdout, "No MCP servers configured.")
		}
		for _, st := range list {
			fmt.Fprintln(stdout, st.Line())
		}
		return 0
	case "login", "logout":
		if len(positional) != 1 {
			fmt.Fprintf(stderr, "glados: mcp %s takes one server name\n", sub)
			return 2
		}
		name := positional[0]
		if sub == "logout" {
			found, err := potat.MCPLogout(cfg, config.SanitizeMCPName(name))
			switch {
			case err != nil:
				fmt.Fprintln(stderr, "glados:", err)
				return 1
			case !found:
				fmt.Fprintf(stdout, "No stored sign-in for %s.\n", name)
			default:
				fmt.Fprintf(stdout, "Signed out of %s.\n", name)
			}
			return 0
		}
		s := login
		if s.URL != "" {
			s.Name = config.SanitizeMCPName(name)
			if oauth != (config.MCPOAuth{}) {
				s.OAuth = &oauth
			}
		} else if found, ok := potat.FindMCP(cfg, name); ok {
			s = found
		} else {
			fmt.Fprintf(stderr, "Couldn't complete authentication for %q: no MCP server named %q\n", name, name)
			return 1
		}
		fmt.Fprintf(stdout, "Opening browser to sign in to %s…\n", s.Name)
		if err := potat.MCPLogin(ctx, cfg, s); err != nil {
			if errors.Is(err, context.Canceled) {
				err = errors.New("cancelled")
			}
			fmt.Fprintf(stdout, "Couldn't complete authentication for %q: %v\n", s.Name, err)
			return 1
		}
		fmt.Fprintf(stdout, "Authenticated with %s.\n", s.Name)
		return 0
	}
	fmt.Fprintf(stderr, "glados: unknown mcp command %q (want login, logout or list)\n", sub)
	return 2
}
