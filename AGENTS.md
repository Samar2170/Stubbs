# AGENTS.md

Guidance for agents (and humans) working on stubbs. Trust the code over any
doc; stale documents occasionally live at the repo root (`plan.md`,
`step2.md`, `ui_fixes.md`).

## What stubbs is

A terminal coding agent over OpenRouter. One tool (`bash`, optionally
sandboxed with bwrap), four interaction modes, a Bubble Tea TUI, session
transcripts, budget limits and a benchmark harness under `bench/`.

## Build & test

```bash
go build -o stubbs ./cmd/stubbs
go test ./...
go vet ./...
```

Entry point: `cmd/stubbs/main.go` (flags, config resolution, wiring). The
interactive agent is `src/agent/interactive.go`; the model loop is
`src/agent/agent.go`.

## Agent core

- `Agent` (`src/agent/agent.go`): holds `Messages` (index 0 is the system
  prompt), `Session` (JSONL transcript in `.stubbs/sessions/`), `Environment`,
  and `ModelCalls/Cost/Steps` accounting. `query` sends `getMessages()`;
  since the interactive agent constructs with `contextEnabled=false`,
  `Context` is nil and `Messages` is sent as-is.
- Session transcripts (`src/agent/session.go`): one JSONL record per message
  (`{timestamp, type, content, tool_call_id, name, tool_calls, model}`),
  fsynced per append. `ListSessions()` summarizes the directory (newest
  first, empty/malformed files skipped); `resumeSession(id, model)` replays a
  transcript for appending, dropping legacy tool records whose call was never
  stored (pre-`tool_calls` files) and empty legacy assistant records.
  `NewInteractiveAgentOnSession(...)` + `InteractiveAgent.Resume(ctx)`
  continue a loaded session without appending a task.
- `setSystemPrompt` rewrites `Messages[0]` (and `Session.Messages[0]`); mode
  switches rely on it.
- `Agent.Interceptor` (`func(types.ToolCall) (types.ExecutionOutput, bool)`):
  consulted FIRST in `executeRuns`. `(out, true)` records `out` as the tool
  result without executing; `(zero, false)` runs normally.
- `NewAgent` seeds `Messages[0]` with `SYSTEM_TEMPLATE`.

## Modes (`src/agent/interactive.go`)

`ModeHuman (/u)`, `ModeConfirm (/c)`, `ModeYolo (/y)`, `ModePlan (/p)`.
`ParseMode` accepts "human", "confirm", "yolo", "plan". CLI: `-H`, (default
confirm), `-y`, `-p` in `cmd/stubbs/main.go`.

- `applyMode` swaps the system prompt (`SYSTEM_TEMPLATE` ⇄ `prompts.PlanMode`,
  embedded from `src/prompts/plan-mode.md`), installs/clears the plan-mode
  interceptor, toggles `BashTool.ReadOnly` (sandbox level), and notifies the
  UI. `NewInteractiveAgent` calls `applyModeEffects` so starting in plan mode
  is correct from the first step.
- Plan mode is enforced in two layers:
  1. `planModeInterceptor` (`src/agent/readonly.go`): only bash calls whose
     command passes `planReadOnlyBash` run; everything else is blocked with a
     synthetic error the model can react to. The allowlist is per-segment
     (pipes/`;`/`&&`/`||`/newline), denies redirection (`>`), command
     substitution and quotes it cannot parse, permits a fixed read-only
     command set (plus read-only subcommands for `git`/`go`), and rejects
     write-capable flags (`find -delete`, `sort -o`, `git branch -D`, ...).
     It is a guardrail, not a sandbox.
  2. `BashTool.ReadOnly` (`src/tools/sandbox.go`): when bwrap confinement is
     active, plan mode mounts the root `--ro-bind` and uses a tmpfs home, so
     nothing is writable even if the allowlist is fooled.
- `finish()` in plan mode dispatches to `finishPlan()`: the UI's `AskPlan`
  dialog decides. `""` (or Enter) approves in confirm mode, `/y` approves as
  yolo, free text is injected as plan feedback and planning continues, `/u`
  switches to human. Approval injects "The user approved the plan. Implement
  it now." and hands control back to the model.
- `/p` inside `confirmCalls` rejects the pending commands ("Commands not
  executed. Switching to plan mode."); inside `finish` it injects "The user
  asked to switch to plan mode." and continues.

## TUI (`src/tui/`)

- Dialogs are bottom sheets keyed by `dialogKind` (`dlgHelp`, `dlgConfirm`,
  `dlgExit`, `dlgModels`, `dlgPlan`); option lists live in `dialog.go`
  (`confirmOptions`, `exitOptions`, `planOptions`). `Ask*` methods block on a
  reply channel resolved by the Update loop.
- The plan dialog: Enter/y approves (option 0), `/y` via option 1, `n`
  selects feedback (swaps to an `inReject` composer answering the same reply
  channel), `h` selects human mode, `esc`/`ctrl+c` resolve as interrupted.
- Mode is rendered as a header badge (`styles.modeBadge`); commands menu lists
  `/u /c /y /p`.
- `/sessions` (task prompt only): fetches `agent.ListSessions` off the Update
  loop (`App.SetSessionsHandler`), opens the `dlgSessions` picker (paged like
  `dlgModels`: type-to-filter, windowed rows), and resolves the pending task
  prompt with `inputResult.resumeID`. `main.go` then swaps in an agent built
  with `NewInteractiveAgentOnSession` and calls `Resume`; UI callbacks in
  main.go go through a mutex-guarded accessor so they follow the swap.
  `App.ShowResumed` replays the last 50 messages as transcript blocks.
- Text selection/mouse handling is intricate: see the tests in `tui_test.go`
  and `mouse_e2e_test.go` before touching layout/render paths.

## Tests

- `src/agent/interactive_test.go`: `stubUI` (with `askConfirm`, `askPlan`,
  `askNewLimits`, info counter) and `stubEnv` (counts executions);
  `planTestAgent` builds an agent with a given mode and applies mode effects
  like the real constructor.
- `src/agent/readonly_test.go`: table-driven allowlist cases.
- `src/tools/sandbox_test.go`: sandbox argv shape always; real bwrap behavior
  skipped unless `SandboxAvailable("bwrap")`.
- `src/tui/tui_test.go`: dialog key bindings resolve the reply channels.

## Conventions

- No comments unless the code is genuinely non-obvious; explain WHY.
- Errors wrap with context; tool failures surface as `ExecutionOutput`
  errors, not Go errors, so the model can react.
- `Session.Append` must stay crash-safe (fsync per record).
- The `Tool` contract is `Name/Description/Parameters/Execute`; `bash` is the
  only registered tool — file access goes through it.
