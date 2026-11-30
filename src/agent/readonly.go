package agent

import (
	"fmt"
	"strings"
	"stubbs/src/types"
)

// planReadOnlyCommands are the bare commands plan mode allows: they only
// read files or report harmless system state. Commands with write-capable
// flags are guarded by planWriteFlags.
var planReadOnlyCommands = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true,
	"rg": true, "find": true, "wc": true, "file": true, "stat": true,
	"pwd": true, "tree": true, "du": true, "sort": true, "uniq": true,
	"which": true, "whoami": true, "uname": true, "date": true,
	"printenv": true, "ps": true, "echo": true,
}

// planWriteFlags maps allowlisted commands to flags that turn them into
// writers; a command using one is rejected.
var planWriteFlags = map[string]map[string]bool{
	"find": {"-delete": true, "-exec": true, "-execdir": true, "-ok": true, "-okdir": true, "-fprint": true, "-fprintf": true, "-fls": true},
	"sort": {"-o": true, "--output": true},
	"date": {"-s": true, "--set": true},
}

// planReadOnlyGitSubcommands are the git subcommands plan mode allows.
var planReadOnlyGitSubcommands = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "blame": true,
	"branch": true, "tag": true, "ls-files": true, "describe": true,
	"rev-parse": true, "shortlog": true, "reflog": true, "grep": true,
}

// planReadOnlyGoSubcommands are the go subcommands plan mode allows.
var planReadOnlyGoSubcommands = map[string]bool{
	"list": true, "doc": true,
}

// planModeInterceptor is the plan-mode execution guard: every bash command
// must pass the read-only allowlist, and non-bash tools are blocked outright.
// Allowed calls return (zero, false) so executeRuns runs them normally.
func planModeInterceptor(call types.ToolCall) (types.ExecutionOutput, bool) {
	if call.Function.Name != "bash" {
		return blockedInPlanMode(call.Function.Name), true
	}
	if planReadOnlyBash(CommandOf(call)) {
		return types.ExecutionOutput{}, false
	}
	return blockedInPlanMode("bash"), true
}

func blockedInPlanMode(name string) types.ExecutionOutput {
	return types.ExecutionOutput{
		Error: fmt.Sprintf(
			"plan mode: %s blocked. Only read-only commands are allowed "+
				"(ls, cat, head, tail, grep, rg, find, wc, git status/log/diff/show, go list/doc, ...). "+
				"Explore read-only, finish your plan, or ask the user to switch modes.",
			name),
		Code: -1,
	}
}

// planReadOnlyBash reports whether a bash command line stays read-only. It is
// a guardrail against accidental writes, not a security boundary: the
// definitive wall is the read-only bubblewrap sandbox when confinement is
// available.
func planReadOnlyBash(cmd string) bool {
	s := strings.TrimSpace(cmd)
	if s == "" {
		return false
	}
	// Command substitution can hide arbitrary writers; refuse it outright.
	if strings.Contains(s, "$(") || strings.Contains(s, "`") {
		return false
	}
	s, ok := stripQuoted(s)
	if !ok {
		return false // unbalanced quote
	}
	if strings.Contains(s, ">") {
		return false // redirection writes to a file
	}
	for _, seg := range splitSegments(s) {
		if !segmentReadOnly(seg) {
			return false
		}
	}
	return true
}

// stripQuoted removes the contents of single- and double-quoted spans so
// pipes inside quotes are not mistaken for shell operators. ok is false when
// quotes are unbalanced.
func stripQuoted(s string) (string, bool) {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++ // escaped char inside double quotes
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '\\' && i+1 < len(s):
			b.WriteByte(c)
			i++
			b.WriteByte(s[i])
		default:
			b.WriteByte(c)
		}
	}
	if quote != 0 {
		return "", false
	}
	return b.String(), true
}

// splitSegments cuts a command line at the shell separators &&, ||, |, ; and
// newline; every resulting segment must independently pass the allowlist.
func splitSegments(s string) []string {
	s = strings.ReplaceAll(s, "\n", "\x00")
	s = strings.ReplaceAll(s, "&&", "\x00")
	s = strings.ReplaceAll(s, "||", "\x00")
	s = strings.ReplaceAll(s, "|", "\x00")
	s = strings.ReplaceAll(s, ";", "\x00")
	return strings.Split(s, "\x00")
}

// segmentReadOnly checks one pipeline segment: its first token must be an
// allowlisted read-only command, with read-only arguments for git, go and
// flag-capable commands.
func segmentReadOnly(seg string) bool {
	fields := strings.Fields(seg)
	if len(fields) == 0 {
		return true // empty segment (e.g. trailing separator)
	}
	switch head := fields[0]; head {
	case "git":
		if len(fields) < 2 || !planReadOnlyGitSubcommands[fields[1]] {
			return false
		}
		return !gitArgsWrite(fields[2:])
	case "go":
		if len(fields) < 2 || !planReadOnlyGoSubcommands[fields[1]] {
			return false
		}
		return !goArgsWrite(fields[2:])
	default:
		if !planReadOnlyCommands[head] {
			return false
		}
		return !argsWrite(planWriteFlags[head], fields[1:])
	}
}

// argsWrite reports whether any argument is a write-capable flag, matching
// exact flags and their "--flag=value" forms.
func argsWrite(deny map[string]bool, args []string) bool {
	if len(deny) == 0 {
		return false
	}
	for _, a := range args {
		if deny[a] {
			return true
		}
		for f := range deny {
			if strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

// gitArgsWrite rejects git arguments that mutate state or write files:
// branch/tag deletion and moving, forced updates, upstream changes, output
// files and stdin-driven input.
func gitArgsWrite(args []string) bool {
	for _, a := range args {
		switch {
		case a == "-d", a == "-D", strings.HasPrefix(a, "--delete"),
			a == "-m", a == "-M", strings.HasPrefix(a, "--move"),
			strings.HasPrefix(a, "--copy"), a == "-f", strings.HasPrefix(a, "--force"),
			strings.HasPrefix(a, "--output"), strings.HasPrefix(a, "--stdin"),
			a == "-u", strings.HasPrefix(a, "--set-upstream"):
			return true
		}
	}
	return false
}

// goArgsWrite rejects go arguments that mutate the module graph or source:
// module rewriting, updates, fixes and downloads.
func goArgsWrite(args []string) bool {
	for _, a := range args {
		switch {
		case a == "-u", a == "-w", a == "-fix", strings.HasPrefix(a, "-get"),
			strings.HasPrefix(a, "-modfile"), a == "-mod=mod":
			return true
		}
	}
	return false
}
