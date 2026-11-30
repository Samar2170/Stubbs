package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"stubbs/src/config"
	"stubbs/src/types"
)

func setSessionsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := config.SessionsDir
	config.SessionsDir = dir
	t.Cleanup(func() { config.SessionsDir = old })
	return dir
}

func writeSessionFile(t *testing.T, dir, name string, recs []sessionRecord) {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListSessions(t *testing.T) {
	dir := setSessionsDir(t)
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	writeSessionFile(t, dir, "session_7.jsonl", []sessionRecord{
		{Timestamp: base, Type: types.RoleUser, Content: "fix the flaky test\nin CI", Model: "m/old"},
		{Timestamp: base.Add(time.Minute), Type: types.RoleAssistant, Content: "on it",
			ToolCalls: []types.ToolCall{{ID: "c1", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}},
			Model:     "m/old"},
		{Timestamp: base.Add(2 * time.Minute), Type: types.RoleTool, Content: "out", ToolCallID: "c1", Name: "bash", Model: "m/old"},
		{Timestamp: base.Add(3 * time.Minute), Type: types.RoleAssistant, Content: "done", Model: "m/new"},
	})
	writeSessionFile(t, dir, "session_8.jsonl", nil) // empty: skipped
	garbage := filepath.Join(dir, "session_9.jsonl")
	if err := os.WriteFile(garbage, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSessionFile(t, dir, "session_10.jsonl", []sessionRecord{
		{Timestamp: base.Add(time.Hour), Type: types.RoleUser, Content: "newer task", Model: "m/new"},
	})

	sessions, err := ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2 (empty and malformed files skipped): %+v", len(sessions), sessions)
	}
	if sessions[0].Id != 10 {
		t.Fatalf("sessions should be newest first, got %d then %d", sessions[0].Id, sessions[1].Id)
	}
	s := sessions[1]
	if s.Id != 7 {
		t.Fatalf("id = %d, want 7", s.Id)
	}
	if s.Messages != 4 {
		t.Errorf("messages = %d, want 4", s.Messages)
	}
	if s.Model != "m/new" {
		t.Errorf("model = %q, want the last model m/new", s.Model)
	}
	if s.Preview != "fix the flaky test in CI" {
		t.Errorf("preview = %q, want the first user record, whitespace-collapsed", s.Preview)
	}
	if !s.CreatedAt.Equal(base) {
		t.Errorf("created = %v, want %v", s.CreatedAt, base)
	}
}

func TestAppendRecordsToolCalls(t *testing.T) {
	setSessionsDir(t)
	s, err := newSession("m/1", "sys")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	msg := types.Message{
		Role:    types.RoleAssistant,
		Content: "running",
		ToolCalls: []types.ToolCall{
			{ID: "c9", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}},
		},
	}
	if err := s.Append(msg); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(SessionPath(s.Id))
	if err != nil {
		t.Fatal(err)
	}
	var rec sessionRecord
	if err := json.Unmarshal(b[:len(b)-1], &rec); err != nil {
		t.Fatalf("stored line is not valid JSON: %v", err)
	}
	if len(rec.ToolCalls) != 1 || rec.ToolCalls[0].ID != "c9" {
		t.Fatalf("tool calls not stored: %+v", rec)
	}
}

func TestResumeSessionDropsOrphanToolMessages(t *testing.T) {
	dir := setSessionsDir(t)
	// Legacy transcript: the assistant record carries no tool_calls, so the
	// tool record that follows is unanswerable.
	writeSessionFile(t, dir, "session_42.jsonl", []sessionRecord{
		{Type: types.RoleUser, Content: "go", Model: "m/1"},
		{Type: types.RoleAssistant, Content: "", Model: "m/1"},
		{Type: types.RoleTool, Content: "orphan output", ToolCallID: "lost", Name: "bash", Model: "m/1"},
		{Type: types.RoleAssistant, Content: "halfway", Model: "m/1"},
	})
	s, err := resumeSession(42, "m/2")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.History()
	if len(got) != 3 {
		t.Fatalf("resumed %d messages, want [system, user, assistant]: %+v", len(got), got)
	}
	if got[0].Role != types.RoleSystem || got[0].Content != SYSTEM_TEMPLATE {
		t.Errorf("first message must be the system prompt, got %+v", got[0])
	}
	if got[1].Role != types.RoleUser || got[1].Content != "go" {
		t.Errorf("user message not loaded: %+v", got[1])
	}
	if got[2].Role != types.RoleAssistant || got[2].Content != "halfway" {
		t.Errorf("assistant message not loaded: %+v", got[2])
	}
}

func TestResumeSessionKeepsPairedToolCalls(t *testing.T) {
	dir := setSessionsDir(t)
	writeSessionFile(t, dir, "session_5.jsonl", []sessionRecord{
		{Type: types.RoleUser, Content: "list it", Model: "m/1"},
		{Type: types.RoleAssistant, Content: "listing",
			ToolCalls: []types.ToolCall{{ID: "a", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}},
			Model:     "m/1"},
		{Type: types.RoleTool, Content: "files", ToolCallID: "a", Name: "bash", Model: "m/1"},
	})
	s, err := resumeSession(5, "m/1")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.History()
	if len(got) != 4 {
		t.Fatalf("resumed %d messages, want 4: %+v", len(got), got)
	}
	if len(got[2].ToolCalls) != 1 || got[2].ToolCalls[0].ID != "a" {
		t.Errorf("assistant tool calls not restored: %+v", got[2])
	}
	if got[3].Role != types.RoleTool || got[3].ToolCallID != "a" {
		t.Errorf("tool result not restored: %+v", got[3])
	}
}

func TestResumeAppendsToSameFile(t *testing.T) {
	dir := setSessionsDir(t)
	writeSessionFile(t, dir, "session_11.jsonl", []sessionRecord{
		{Type: types.RoleUser, Content: "go", Model: "m/1"},
		{Type: types.RoleAssistant, Content: "hi", Model: "m/1"},
	})
	path := SessionPath(11)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := resumeSession(11, "m/2")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(types.Message{Role: types.RoleUser, Content: "continue"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() <= before.Size() {
		t.Fatalf("resume must append to the original file: %d -> %d", before.Size(), after.Size())
	}
	lines := stringsCountLines(t, path)
	if lines != 3 {
		t.Errorf("file has %d records, want the original 2 + 1 appended", lines)
	}
}

func stringsCountLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range splitLines(b) {
		if len(l) > 0 {
			n++
		}
	}
	return n
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i])
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

func TestResumeEmptySessionFails(t *testing.T) {
	dir := setSessionsDir(t)
	if err := os.WriteFile(filepath.Join(dir, "session_3.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resumeSession(3, "m"); err == nil {
		t.Fatal("resuming an empty transcript must fail")
	}
}
