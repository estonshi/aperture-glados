package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/market"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// 管理命令：glados mcp get / add / add-json / remove、glados plugin（含市场和安装）、glados agents、glados skills（dev-docs/07-cli.md §7.4）。
// 写法照 claude 的同名命令；这些命令只读写配置，不调模型。

// subFlag 是管理命令自己的一个参数；value 表示后面带一个值，可以重复写。
type subFlag struct {
	names []string
	value bool
}

// subArgs 是解析好的管理命令参数：vals 按第一个名字记，-- 后面的都进 pos。
type subArgs struct {
	o    *options
	pos  []string
	vals map[string][]string
}

func (a subArgs) one(name string) string {
	if v := a.vals[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func (a subArgs) has(name string) bool { _, ok := a.vals[name]; return ok }

// parseSub 认自己的参数和 glados mcp 也认的那几个通用参数（--cwd、--config-dir…），别的以 - 开头的报错。
func parseSub(args []string, flags []subFlag) (subArgs, error) {
	a := subArgs{o: &options{}, vals: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			a.pos = append(a.pos, args[i+1:]...)
			break
		}
		name, inline, hasInline := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "-") || name == "-" {
			a.pos = append(a.pos, args[i])
			continue
		}
		val := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("option %s needs a value", name)
			}
			i++
			return args[i], nil
		}
		if j := slices.IndexFunc(flags, func(f subFlag) bool { return slices.Contains(f.names, name) }); j >= 0 {
			key := flags[j].names[0]
			if !flags[j].value {
				a.vals[key] = append(a.vals[key], "")
				continue
			}
			v, err := val()
			if err != nil {
				return a, err
			}
			a.vals[key] = append(a.vals[key], v)
			continue
		}
		if !slices.Contains(mcpShared, name) {
			return a, fmt.Errorf("unknown option %s", name)
		}
		spec := findSpec(name)
		var vals []string
		if spec.kind != boolArg {
			v, err := val()
			if err != nil {
				return a, err
			}
			vals = []string{v}
		}
		if err := spec.set(a.o, vals); err != nil {
			return a, err
		}
	}
	return a, nil
}

// manage 是各管理命令共用的外壳：解析参数、读配置，出错按 claude 的习惯退出码 1，用法不对是 2。
func manage(args []string, flags []subFlag, stderr io.Writer, run func(a subArgs, cfg *config.Config) error) int {
	a, err := parseSub(args, flags)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}
	cfg, err := config.Load(a.o.flags, os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}
	if err := run(a, cfg); err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		if _, ok := err.(usageError); ok {
			return 2
		}
		return 1
	}
	return 0
}

type usageError string

func (e usageError) Error() string { return string(e) }

func warn(stderr io.Writer, warnings []string) {
	for _, w := range warnings {
		fmt.Fprintln(stderr, "glados:", w)
	}
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

var scopeFlag = subFlag{[]string{"--scope", "-s"}, true}

// runMCPManage 是 glados mcp get / add / add-json / remove。
func runMCPManage(ctx context.Context, sub string, args []string, stdout, stderr io.Writer) int {
	switch sub {
	case "get":
		return manage(args, nil, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) != 1 {
				return usageError("usage: glados mcp get <name>")
			}
			return mcpGet(ctx, cfg, a.pos[0], stdout)
		})
	case "add":
		flags := []subFlag{{[]string{"--transport", "-t"}, true}, {[]string{"--env", "-e"}, true}, {[]string{"--header", "-H"}, true}, scopeFlag}
		return manage(args, flags, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) < 2 {
				return usageError("usage: glados mcp add [-t stdio|http] [-e KEY=value]… [-H \"Name: value\"]… [-s user|project] <name> <command or url> [args…]")
			}
			entry, err := mcpEntry(a)
			if err != nil {
				return err
			}
			return mcpAdd(cfg, a.one("--scope"), a.pos[0], entry, stdout)
		})
	case "add-json":
		return manage(args, []subFlag{scopeFlag}, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) != 2 {
				return usageError("usage: glados mcp add-json [-s user|project] <name> <json>")
			}
			return mcpAdd(cfg, a.one("--scope"), a.pos[0], json.RawMessage(a.pos[1]), stdout)
		})
	case "remove":
		return manage(args, []subFlag{scopeFlag}, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) != 1 {
				return usageError("usage: glados mcp remove [-s user|project] <name>")
			}
			return mcpRemove(cfg, a.one("--scope"), a.pos[0], stdout)
		})
	}
	return -1
}

// mcpEntry 照 claude mcp add 拼出 mcp.json 里的一条：http 要地址和 header，stdio 要命令、参数和 env。
func mcpEntry(a subArgs) (json.RawMessage, error) {
	transport := a.one("--transport")
	if transport == "" {
		transport = "stdio"
	}
	m := map[string]any{"type": transport}
	switch transport {
	case "stdio":
		if a.has("--header") {
			return nil, usageError("--header only applies to http servers")
		}
		m["command"] = a.pos[1]
		if len(a.pos) > 2 {
			m["args"] = a.pos[2:]
		}
		if env := a.vals["--env"]; len(env) > 0 {
			kv := map[string]string{}
			for _, e := range env {
				k, v, ok := strings.Cut(e, "=")
				if !ok || k == "" {
					return nil, usageError(fmt.Sprintf("--env %q is not KEY=value", e))
				}
				kv[k] = v
			}
			m["env"] = kv
		}
	case "http":
		if len(a.pos) > 2 {
			return nil, usageError("an http server takes a url and no arguments")
		}
		if a.has("--env") {
			return nil, usageError("--env only applies to stdio servers")
		}
		m["url"] = a.pos[1]
		if hs := a.vals["--header"]; len(hs) > 0 {
			h := map[string]string{}
			for _, s := range hs {
				k, v, ok := strings.Cut(s, ":")
				if !ok {
					return nil, usageError(fmt.Sprintf("--header %q is not \"Name: value\"", s))
				}
				h[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
			m["headers"] = h
		}
	default:
		return nil, fmt.Errorf("transport %s is not supported; use stdio or http", transport)
	}
	return json.Marshal(m)
}

func mcpAdd(cfg *config.Config, scope, name string, entry json.RawMessage, stdout io.Writer) error {
	if scope == "" {
		scope = "user"
	}
	path, err := cfg.MCPFile(scope)
	if err != nil {
		return err
	}
	if err := config.AddMCPServer(path, name, entry); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Added MCP server %s to %s config (%s)\n", name, scope, path)
	return nil
}

func mcpRemove(cfg *config.Config, scope, name string, stdout io.Writer) error {
	scopes := []string{"user", "project"}
	if scope != "" {
		scopes = []string{scope}
	}
	var found []string
	for _, s := range scopes {
		path, err := cfg.MCPFile(s)
		if err != nil {
			return err
		}
		if config.HasMCPServer(path, name) {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return fmt.Errorf("no MCP server named %s in the %s config", name, strings.Join(scopes, " or "))
	case 2:
		return usageError(fmt.Sprintf("%s exists in both the user and project config; pick one with -s user or -s project", name))
	}
	path, _ := cfg.MCPFile(found[0])
	if _, err := config.RemoveMCPServer(path, name); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Removed MCP server %s from %s config (%s)\n", name, found[0], path)
	return nil
}

// mcpGet 照 claude mcp get：先给配置（env 和 header 的值打码），再连一遍报状态。
func mcpGet(ctx context.Context, cfg *config.Config, name string, stdout io.Writer) error {
	s, ok := potat.FindMCP(cfg, name)
	if !ok {
		return fmt.Errorf("no MCP server named %s", name)
	}
	fmt.Fprintf(stdout, "%s:\n  Scope: %s", s.Name, s.Scope)
	if s.Source != "" {
		fmt.Fprintf(stdout, " (%s)", s.Source)
	}
	fmt.Fprintf(stdout, "\n  Type: %s\n", s.Type)
	if s.Type == "stdio" {
		fmt.Fprintf(stdout, "  Command: %s\n", s.Command)
		if len(s.Args) > 0 {
			fmt.Fprintf(stdout, "  Args: %s\n", strings.Join(s.Args, " "))
		}
		printMasked(stdout, "Environment", s.Env, "=")
	} else {
		fmt.Fprintf(stdout, "  URL: %s\n", s.URL)
		printMasked(stdout, "Headers", s.Headers, ": ")
	}
	list, err := potat.MCPList(ctx, cfg)
	if err != nil {
		return err
	}
	for _, st := range list {
		if st.Name == s.Name {
			_, state, _ := strings.Cut(st.Line(), " - ")
			fmt.Fprintf(stdout, "  Status: %s\n", state)
		}
	}
	return nil
}

func printMasked(w io.Writer, label string, m map[string]string, sep string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	fmt.Fprintf(w, "  %s:\n", label)
	for _, k := range keys {
		fmt.Fprintf(w, "    %s%s***\n", k, sep)
	}
}

// runPlugin 是 glados plugin list / enable / disable / install / uninstall / update / marketplace。
func runPlugin(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: glados plugin list [--available] [--json] | install <plugin>[@marketplace] [-s user|project|local] | uninstall <plugin> [-s] [--keep-data] | update <plugin> [-s] | enable <plugin> [-s] | disable [<plugin>] [-a] [-s] | marketplace add|list|remove|update")
		return 2
	}
	sub, rest := args[0], args[1:]
	jsonFlag := subFlag{[]string{"--json"}, false}
	switch sub {
	case "marketplace":
		return runMarketplace(rest, stdout, stderr)
	case "install", "i", "uninstall", "remove", "update":
		return runPluginInstall(sub, rest, stdout, stderr)
	case "list":
		return manage(rest, []subFlag{jsonFlag, {[]string{"--available"}, false}}, stderr, func(a subArgs, cfg *config.Config) error {
			list, warnings := potat.ListPlugins(cfg)
			warn(stderr, warnings)
			if a.has("--available") {
				return listAvailable(a, cfg, list, stdout, stderr)
			}
			if a.has("--json") {
				return printJSON(stdout, nonNil(list))
			}
			if len(list) == 0 {
				fmt.Fprintln(stdout, "No plugins installed.")
				return nil
			}
			tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "PLUGIN\tVERSION\tSCOPE\tSTATUS\tPATH")
			for _, p := range list {
				status := map[bool]string{true: "enabled", false: "disabled"}[p.Enabled]
				scope := p.Scope
				if p.Source == "dir" {
					scope, status = "--plugin-dir", "always on"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.ID, dash(p.Version), dash(scope), status, p.Path)
			}
			return tw.Flush()
		})
	case "enable", "disable":
		on := sub == "enable"
		flags := []subFlag{scopeFlag, jsonFlag}
		if !on {
			flags = append(flags, subFlag{[]string{"--all", "-a"}, false})
		}
		return manage(rest, flags, stderr, func(a subArgs, cfg *config.Config) error {
			var ids []string
			switch {
			case a.has("--all") && len(a.pos) == 0:
				list, _ := potat.ListPlugins(cfg)
				for _, p := range list {
					if p.Enabled && p.Source == "installed" {
						ids = append(ids, p.ID)
					}
				}
			case len(a.pos) == 1 && !a.has("--all"):
				ids = a.pos
			default:
				return usageError(fmt.Sprintf("usage: glados plugin %s <plugin> [-s user|project|local]", sub))
			}
			for _, id := range ids {
				path, err := potat.SetPluginEnabled(cfg, id, a.one("--scope"), on)
				if err != nil {
					return err
				}
				if a.has("--json") {
					if err := printJSON(stdout, map[string]any{"plugin": id, "enabled": on, "settings": path}); err != nil {
						return err
					}
					continue
				}
				fmt.Fprintf(stdout, "%s plugin %s (%s)\n", map[bool]string{true: "Enabled", false: "Disabled"}[on], id, path)
			}
			return nil
		})
	}
	fmt.Fprintf(stderr, "glados: unknown plugin command %q\n", sub)
	return 2
}

// listAvailable 是 glados plugin list --available：JSON 里 installed 是装了的，available 是各市场里能装的。
func listAvailable(a subArgs, cfg *config.Config, installed []potat.PluginListing, stdout, stderr io.Writer) error {
	avail, warnings := market.ListAvailable(cfg)
	warn(stderr, warnings)
	if a.has("--json") {
		return printJSON(stdout, map[string]any{"installed": nonNil(installed), "available": nonNil(avail)})
	}
	if len(avail) == 0 {
		fmt.Fprintln(stdout, "No plugins available. Add a marketplace with: glados plugin marketplace add <source>")
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PLUGIN\tVERSION\tDESCRIPTION")
	for _, p := range avail {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", p.PluginID, dash(p.Version), clip(p.Description, 80))
	}
	return tw.Flush()
}

// runPluginInstall 是 glados plugin install / uninstall / update；--json 时成功失败都打一行结果，失败带 failureCode。
func runPluginInstall(sub string, args []string, stdout, stderr io.Writer) int {
	flags := []subFlag{scopeFlag, {[]string{"--json"}, false}}
	if sub == "uninstall" || sub == "remove" {
		flags = append(flags, subFlag{[]string{"--keep-data"}, false})
	}
	return manage(args, flags, stderr, func(a subArgs, cfg *config.Config) error {
		if len(a.pos) != 1 {
			return usageError(fmt.Sprintf("usage: glados plugin %s <plugin> [-s user|project|local]", sub))
		}
		var res market.Result
		var err error
		switch sub {
		case "install", "i":
			res, err = market.Install(context.Background(), cfg, a.pos[0], a.one("--scope"))
		case "update":
			res, err = market.Update(context.Background(), cfg, a.pos[0], a.one("--scope"))
		default:
			res, err = market.Uninstall(cfg, a.pos[0], a.one("--scope"), a.has("--keep-data"))
		}
		if a.has("--json") {
			if err != nil {
				_ = printJSON(stdout, map[string]any{"outcome": "error", "failureCode": market.Code(err), "message": err.Error()})
				return err
			}
			return printJSON(stdout, struct {
				Outcome string `json:"outcome"`
				market.Result
			}{"ok", res})
		}
		if err != nil {
			return err
		}
		switch {
		case sub == "uninstall" || sub == "remove":
			fmt.Fprintf(stdout, "Uninstalled %s (%s scope)\n", res.ID, res.Scope)
		case res.Unchanged:
			fmt.Fprintf(stdout, "%s %s is already installed and up to date (%s scope)\n", res.ID, res.Version, res.Scope)
		case res.Previous != "" && res.Previous != res.Version:
			fmt.Fprintf(stdout, "Updated %s from %s to %s (%s scope)\n", res.ID, res.Previous, res.Version, res.Scope)
		default:
			fmt.Fprintf(stdout, "Installed %s %s (%s scope)\n  %s\n", res.ID, res.Version, res.Scope, res.InstallPath)
		}
		return nil
	})
}

// runMarketplace 是 glados plugin marketplace add / list / remove / update。
func runMarketplace(args []string, stdout, stderr io.Writer) int {
	usage := "usage: glados plugin marketplace add <owner/repo | git URL | path | " + market.DirectoryName + "> | list [--json] | remove <name> | update [<name>]"
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	sub, rest := args[0], args[1:]
	return manage(rest, []subFlag{{[]string{"--json"}, false}}, stderr, func(a subArgs, cfg *config.Config) error {
		switch {
		case sub == "add" && len(a.pos) == 1:
			m, err := market.AddMarketplace(context.Background(), cfg, a.pos[0])
			if market.Code(err) == "already_added" {
				fmt.Fprintf(stdout, "Marketplace %s is already added\n", m.Name)
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Added marketplace %s\n", m.Name)
			return nil
		case sub == "list" && len(a.pos) == 0:
			list, err := market.ListMarketplaces(cfg)
			if err != nil {
				return err
			}
			if a.has("--json") {
				rows := make([]map[string]any, 0, len(list))
				for _, m := range list {
					row := map[string]any{"name": m.Name, "source": m.Source.Source, "installLocation": m.InstallLocation, "lastUpdated": m.LastUpdated}
					for k, v := range map[string]string{"repo": m.Source.Repo, "url": m.Source.URL, "path": m.Source.Path, "ref": m.Source.Ref} {
						if v != "" {
							row[k] = v
						}
					}
					rows = append(rows, row)
				}
				return printJSON(stdout, rows)
			}
			if len(list) == 0 {
				fmt.Fprintln(stdout, "No marketplaces added.")
				return nil
			}
			tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "MARKETPLACE\tSOURCE\tUPDATED")
			for _, m := range list {
				src := m.Source.Source + ": " + cmp.Or(m.Source.Repo, m.Source.URL, m.Source.Path)
				if m.Source.Ref != "" {
					src += "#" + m.Source.Ref
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", m.Name, src, dash(m.LastUpdated))
			}
			return tw.Flush()
		case (sub == "remove" || sub == "rm") && len(a.pos) == 1:
			removed, err := market.RemoveMarketplace(cfg, a.pos[0])
			for _, id := range removed {
				fmt.Fprintf(stdout, "Uninstalled %s\n", id)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Removed marketplace %s\n", a.pos[0])
			return nil
		case sub == "update" && len(a.pos) <= 1:
			done, err := market.UpdateMarketplace(context.Background(), cfg, strings.Join(a.pos, ""))
			for _, n := range done {
				fmt.Fprintf(stdout, "Updated marketplace %s\n", n)
			}
			return err
		}
		return usageError(usage)
	})
}

// runExtensions 是 glados agents / skills 的 list / create / remove，两组只差文件的样子。
func runExtensions(kind string, args []string, stdout, stderr io.Writer) int {
	usage := fmt.Sprintf("usage: glados %s list [--json] | create <name> -d <description> [--prompt <text>]%s [-s project|user] | remove <name> [-s project|user]",
		kind, map[string]string{"agents": " [--tools <list>] [--model <tier>]", "skills": ""}[kind])
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return manage(rest, []subFlag{{[]string{"--json"}, false}}, stderr, func(a subArgs, cfg *config.Config) error {
			type row struct{ name, source, model, desc, path string }
			var rows []row
			var data any
			if kind == "agents" {
				list, warnings := potat.ListAgents(cfg)
				warn(stderr, warnings)
				data = nonNil(list)
				for _, l := range list {
					rows = append(rows, row{l.Name, l.Source, l.Model, l.Description, l.Path})
				}
			} else {
				list, warnings := potat.ListSkills(context.Background(), cfg)
				warn(stderr, warnings)
				data = nonNil(list)
				for _, l := range list {
					rows = append(rows, row{l.Name, l.Source, "", l.Description, l.Path})
				}
			}
			if a.has("--json") {
				return printJSON(stdout, data)
			}
			if len(rows) == 0 {
				fmt.Fprintf(stdout, "No %s.\n", kind)
				return nil
			}
			tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
			if kind == "agents" {
				fmt.Fprintln(tw, "NAME\tSOURCE\tMODEL\tDESCRIPTION")
			} else {
				fmt.Fprintln(tw, "NAME\tSOURCE\tDESCRIPTION")
			}
			for _, r := range rows {
				if kind == "agents" {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.name, r.source, dash(r.model), clip(r.desc, 80))
				} else {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", r.name, r.source, clip(r.desc, 80))
				}
			}
			return tw.Flush()
		})
	case "create":
		flags := []subFlag{{[]string{"--description", "-d"}, true}, {[]string{"--prompt"}, true}, scopeFlag}
		if kind == "agents" {
			flags = append(flags, subFlag{[]string{"--tools"}, true}, subFlag{[]string{"--model"}, true})
		}
		return manage(rest, flags, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) != 1 {
				return usageError(usage)
			}
			scope := a.one("--scope")
			if scope == "" {
				scope = "project"
			}
			var path string
			var err error
			if kind == "agents" {
				path, err = potat.CreateAgent(cfg, scope, a.pos[0], a.one("--description"), config.SplitRules(a.one("--tools")), a.one("--model"), a.one("--prompt"))
			} else {
				path, err = potat.CreateSkill(cfg, scope, a.pos[0], a.one("--description"), a.one("--prompt"))
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Created %s\n", path)
			if a.one("--prompt") == "" {
				fmt.Fprintf(stdout, "Write the instructions below the front matter in that file.\n")
			}
			return nil
		})
	case "remove":
		return manage(rest, []subFlag{scopeFlag}, stderr, func(a subArgs, cfg *config.Config) error {
			if len(a.pos) != 1 {
				return usageError(usage)
			}
			path, err := potat.RemoveExtension(cfg, kind, a.one("--scope"), a.pos[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Removed %s\n", path)
			return nil
		})
	}
	fmt.Fprintf(stderr, "glados: unknown %s command %q\n", kind, sub)
	return 2
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// nonNil 让空列表输出成 []，不是 null。
func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
