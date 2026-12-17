# Architecture and runtime surfaces

## Overview

This repo ships one binary:

- `straddle` — the interactive and scriptable user CLI

Human-friendly and agent-friendly modes are backed by the same Cobra
command tree and shared policy code, so humans and agents see the same
business rules.

## Entry points

- `cmd/straddle/main.go` calls `cli.Execute()`.
- `internal/cli/root.go` defines the root Cobra command, persistent flags, usage/error handling, and root execution path.

## CLI surface

The root command supports both human-friendly and agent-friendly output modes. Notable root flags include:

- `--json`
- `--compact`
- `--agent`
- `--human-friendly`
- `--no-input`
- `--yes`
- `--deliver`
- `--profile`
- `--data-source`
- `--account`

Live production writes prompt when stdin is a terminal. Scripts and agents pass `--yes` explicitly; `--no-input` and `--agent` suppress prompting without granting consent. The shared client invokes the CLI consent policy before its write retry loop, and the CLI checks write-preserving redirects too. See [production-write confirmation](../../docs/production-write-confirmation.md).

Agent integration happens through the CLI itself: `--agent` mode,
`agent-context` for runtime introspection, the repo-root `SKILL.md`, and
the `straddle mcp stdio` forwarder to the hosted MCP server. Commands
carry `mcp:read-only` / `mcp:hidden` annotations as inert metadata that
`agent-context` surfaces so agents can detect read-only commands. (An
embedded MCP server was removed before the first release; `mcp stdio`
forwards to the hosted server instead.)

The `api` command has two runtime surfaces:

- `straddle api` and `straddle api <interface>` browse hidden API interfaces.
- `straddle api <method> <path>` calls a raw API path for `GET`, `POST`, `PUT`, `PATCH`, and `DELETE`, using the same client, auth, account scoping, dry-run, verify, redaction, and output rules as the friendly commands.

The API sync workflow regenerates every supported contract-derived endpoint command file wholesale. Each generated file self-registers through `internal/cli/generated_registry.go`. Non-derivable command behavior lives in `internal/cli/overlays_*.go`, keyed by endpoint, while `internal/cli/command_tree.go` controls tree placement. The internal bridge Speedchex, bridge TAN, and reports commands remain hand-authored.

## Important runtime rules

- `Straddle-Account-Id` scoping is centralized in `internal/straddleacct` for every request path.
- Endpoint annotations use `straddle:endpoint`, `straddle:method`, and `straddle:path`; `agent-context` schema version 4 exposes those keys.
- Output formatting must stay stable for agent/JSON use cases.
- The local store is scoped by environment and acting account, and is expected by search, SQL, and analytics workflows.
* Endpoint commands (both generated and hand-authored) enforce required flags locally in both live and dry-run modes before sending any HTTP request. Generated endpoint commands also omit spec defaults from help and agent context since required flags must be provided explicitly, validate structured JSON values (arrays and objects), and validate multipart upload files.
* `doctor` and `agent-context` report selected `runtime_context` (environment, integration type, acting account) without opening the local store.

## Where to look next

- [Domain map](../domain.md)
- [Source map](../source-map.md)
- `internal/cli/root.go`
