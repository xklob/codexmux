package command

import (
	"context"
	"fmt"
	"io"
	"strings"
	"unicode"
)

type Handler func(context.Context, []string) error

type Handlers struct {
	Launch    Handler
	Resume    Handler
	Attach    Handler
	Monitor   Handler
	Send      Handler
	MCPServer Handler
	Supervise Handler
}

type App struct {
	Version  string
	Commit   string
	Out      io.Writer
	Err      io.Writer
	Handlers Handlers
}

func (a App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return a.invoke(ctx, "launch", a.Handlers.Launch, nil)
	}
	switch args[0] {
	case "help", "-h", "--help":
		a.printUsage()
		return 0
	case "version", "-V", "--version":
		fmt.Fprintf(a.Out, "codexmux %s (%s)\n", a.Version, a.Commit)
		return 0
	case "resume":
		return a.invoke(ctx, "resume", a.Handlers.Resume, args[1:])
	case "attach":
		return a.invoke(ctx, "attach", a.Handlers.Attach, args[1:])
	case "monitor":
		return a.invoke(ctx, "monitor", a.Handlers.Monitor, args[1:])
	case "send":
		return a.invoke(ctx, "send", a.Handlers.Send, args[1:])
	case "_mcp-server":
		return a.invoke(ctx, "mcp-server", a.Handlers.MCPServer, args[1:])
	case "_supervise":
		return a.invoke(ctx, "supervisor", a.Handlers.Supervise, args[1:])
	case "--":
		return a.invoke(ctx, "launch", a.Handlers.Launch, args[1:])
	default:
		return a.invoke(ctx, "launch", a.Handlers.Launch, args)
	}
}

func (a App) invoke(ctx context.Context, name string, handler Handler, args []string) int {
	if handler == nil {
		fmt.Fprintf(a.Err, "codexmux: %s is unavailable\n", name)
		return 1
	}
	if err := handler(ctx, args); err != nil {
		fmt.Fprintf(a.Err, "codexmux: %s\n", safeDiagnostic(err.Error()))
		return 1
	}
	return 0
}

func safeDiagnostic(value string) string {
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

func (a App) printUsage() {
	fmt.Fprintln(a.Out, `codexmux - managed parallel Codex sessions

Usage:
  codexmux [CODEX_OPTIONS] [PROMPT]  Launch a new managed Codex instance
  codexmux resume [SESSION_ID]       Resume a saved Codex chat in a new instance
  codexmux attach [INSTANCE]         Attach to a running instance (picker by default)
  codexmux monitor                   Open the read-only live dashboard
  codexmux send [TARGET] [MESSAGE]   Queue a deliberate peer message
  codexmux version                   Print version information

Plain codexmux always starts a new auto-numbered instance. Use -- before Codex
arguments that could be confused with a codexmux subcommand.`)
}
