# Codexmux Agent Instructions

## Controlling plan

- Read `PLAN.md` before changing code or behavior.
- Implement the approved v1 plan without silently expanding scope.
- Keep the monitor strictly read-only. Monitor packages must not import or call message delivery, writable attach, interrupt, stop, or kill functionality.

## Safety and compatibility

- Never run `sudo` or require an all-users installation. Install only into the current user's `~/.local/bin`.
- Never edit the user's global Codex or tmux configuration. Codexmux-specific MCP configuration must be injected per launched process.
- Operate only on the dedicated codexmux tmux server and codexmux-managed instances.
- Treat Codex rollout and TUI formats as versioned, unstable inputs. Isolate compatibility adapters, ignore unknown records safely, and surface unavailable data instead of guessing.
- Never render or persist model reasoning or unredacted raw command output in the monitor.

## Go workflow

- Format changed Go files with `gofmt`.
- Run `go test ./...`, `go vet ./...`, and `git diff --check` before declaring work complete.
- Prefer deterministic tests with isolated temporary state and tmux sockets. Do not interfere with unrelated running Codex or tmux sessions.
- Keep runtime dependencies limited to `codex` and `tmux`; build-time Go modules are acceptable.
