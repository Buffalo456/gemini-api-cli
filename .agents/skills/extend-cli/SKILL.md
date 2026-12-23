---
name: extend-cli
description: >-
  Add or extend commands, flags, and porcelain behavior in gemini-api-cli
  without modifying Speakeasy-generated code. Use when implementing new CLI
  features, wrapping generated commands, adding contract tests, or running full
  CI validation in this repository.
---

# Extending `gemini-api-cli`

## 1. Choose the Extension Point
All hand-written CLI behavior lives in `internal/cli/custom/` and is registered in `internal/cli/custom/register.go`:
- **New subcommand:** Create a builder (`new<Name>Cmd() *cobra.Command`), mark it with `usage.MarkDynamic(cmd)`, and attach it to its parent (or `root` with a `GroupID`: `"create"`, `"understand"`, `"manage"`, or `"advanced"`).
- **Wrap a generated command or add flags:** Look up the command via `findChild`, register flags, call `flagutil.MarkRequestInput` (for request-body flags) and `usage.MarkDynamic(cmd)`, then wrap `cmd.RunE`. Always pass through `usageRequested(c)` and `--schema` early.
- **Custom HTTP endpoints not in OpenAPI:** Use `newRawTransport(cmd)` (`internal/cli/custom/rawhttp.go`), which inherits credentials, `--server-url`, `--api-version`, `--header`, `--timeout`, and keyless `--dry-run`. For redirects, gate target URLs with `t.sameService(nextURL)`.
- **Output & errors:** Use `usageError(...)` (exit 2), `runtimeError(...)` (exit 1), `output.Error(cmd, err)` for API errors, and `emitResult(cmd, deliverable, envelope)` so plain stdout prints only the deliverable while `-o json` / `--jq` / `--agent-mode` emit structured output.

## 2. Check the 40-Line Help Budget
If adding flags to a tier-1 command (`generate`, `image`, `video`, `music`, `tts`, `analyze`, `decide`, `transcribe`, `agent run`, `agent status`, `files`, `voices`), verify line count:
```sh
go run ./cmd/gemini-api <command> --help | wc -l
```
Keep the count `<= 40` and preserve any strings pinned in `tests/contract/help_test.go`.

## 3. Add Contract Tests
Add black-box tests in `tests/contract/` using the shared helpers:
- `runCLI(t, home, env, args...)` / `runCLIWithStdin(...)`
- `plainArgs(server.URL)` / `baseArgs(server.URL)` / `intentDryRunArgs(...)`
- `exitCode(t, res)` to assert exact `0` / `1` / `2` / `3` exit codes
- `dryRunPreviewLines(t, res.stdout)` to assert keyless `--dry-run -o json` request previews

## 4. Validate
Format touched Go files and run the full CI validation pipeline (root module, `staticcheck`, contract tests, `docs/self-hosted/agent-substrate` submodule, and binary `--help`/`--usage` smoke test):
```sh
gofmt -w internal/cli/custom/*.go tests/contract/*.go
./scripts/validate.sh
```
