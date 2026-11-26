package agent

import (
	"strings"
	"testing"

	"stubbs/src/types"
)

func TestPlanReadOnlyBash(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"bare allowlisted", "ls -la", true},
		{"cat", "cat src/agent/agent.go", true},
		{"pipeline of readers", "cat go.mod | grep stubbs | head -3", true},
		{"chained readers", "pwd && ls && cat go.mod", true},
		{"semicolon readers", "ls; cat go.mod", true},
		{"quoted pipe is one grep", `grep -E "foo|bar" src`, true},
		{"single-quoted pipe", "grep 'a|b' src", true},
		{"git status", "git status --short", true},
		{"git log", "git log --oneline -5", true},
		{"git diff", "git diff HEAD~1", true},
		{"git show", "git show HEAD", true},
		{"go list", "go list ./...", true},
		{"go doc", "go doc fmt.Stringer", true},
		{"find plain", "find . -name '*.go'", true},
		{"sort plain", "sort go.mod", true},
		{"date read-only", "date +%F", true},
		{"empty", "", false},
		{"redirect write", "echo hi > out.txt", false},
		{"append write", "echo hi >> out.txt", false},
		{"stderr redirect", "ls 2> err.txt", false},
		{"rm", "rm -rf /", false},
		{"mv", "mv a b", false},
		{"cp", "cp a b", false},
		{"touch", "touch a.txt", false},
		{"mkdir", "mkdir -p a", false},
		{"sed inline", "sed -i 's/a/b/' f", false},
		{"tee", "cat f | tee g", false},
		{"write via pipe", "cat f | wc -l > n.txt", false},
		{"writer in chain", "cat f; rm f", false},
		{"writer in pipe", "echo hi | tee g", false},
		{"writer in or-chain", "ls || rm f", false},
		{"git commit", "git commit -m x", false},
		{"git checkout", "git checkout main", false},
		{"git branch delete", "git branch -D tmp", false},
		{"git tag delete", "git tag -d v1", false},
		{"git force branch", "git branch -f tmp HEAD", false},
		{"git config", "git config user.email a@b", false},
		{"git output file", "git log --output log.txt", false},
		{"go test", "go test ./...", false},
		{"go build", "go build ./...", false},
		{"go mod tidy", "go mod tidy", false},
		{"go mod download", "go mod download", false},
		{"go list update", "go list -m -u all", false},
		{"go list mod=mod", "go list -mod=mod ./...", false},
		{"find delete", "find . -name x -delete", false},
		{"find exec", "find . -name x -exec rm {} ;", false},
		{"find fprintf", "find . -fprint out.txt", false},
		{"sort output flag", "sort -o out go.mod", false},
		{"sort output long", "sort --output=out go.mod", false},
		{"date set", "date -s 2020-01-01", false},
		{"command substitution", `grep "$(cat f)" x`, false},
		{"backtick substitution", "echo `rm -rf /`", false},
		{"unbalanced quote", "grep 'a f", false},
		{"unknown command", "curl https://example.com", false},
		{"env wrapper", "env ls", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := planReadOnlyBash(tc.cmd); got != tc.want {
				t.Fatalf("planReadOnlyBash(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestPlanModeInterceptor(t *testing.T) {
	t.Run("allowlisted bash runs normally", func(t *testing.T) {
		out, blocked := planModeInterceptor(types.ToolCall{
			Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls -la"}`},
		})
		if blocked {
			t.Fatalf("ls should run normally, got %+v", out)
		}
	})
	t.Run("writer bash is blocked", func(t *testing.T) {
		out, blocked := planModeInterceptor(types.ToolCall{
			Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"rm -rf /"}`},
		})
		if !blocked {
			t.Fatal("rm should be blocked")
		}
		if out.Code == 0 || !strings.Contains(out.Error, "plan mode") {
			t.Fatalf("blocked output should explain plan mode, got %+v", out)
		}
	})
	t.Run("non-bash tool is blocked", func(t *testing.T) {
		out, blocked := planModeInterceptor(types.ToolCall{
			Function: types.FunctionCall{Name: "write_file", Arguments: `{}`},
		})
		if !blocked {
			t.Fatal("non-bash tools should be blocked in plan mode")
		}
		if !strings.Contains(out.Error, "write_file") {
			t.Fatalf("block should name the tool, got %q", out.Error)
		}
	})
}
