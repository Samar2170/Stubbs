package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"stubbs/src/config"
	"stubbs/src/types"
	"sync"
	"time"
)

type Session struct {
	Id        uint
	Messages  []types.Message
	CreatedAt time.Time
	mu        sync.Mutex
	model     string
	w         *os.File
}

type sessionRecord struct {
	Timestamp  time.Time        `json:"timestamp"`
	Type       string           `json:"type"`
	Content    string           `json:"content"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCalls  []types.ToolCall `json:"tool_calls,omitempty"`
	Model      string           `json:"model"`
}

// SessionSummary is one resumable session: enough metadata to present a list
// without reading the transcripts again.
type SessionSummary struct {
	Id        uint
	CreatedAt time.Time
	Model     string
	Preview   string
	Messages  int
}

func randomUint() uint {
	return rand.Uint()
}

// SessionPath is the transcript file for a session id.
func SessionPath(id uint) string {
	return filepath.Join(config.SessionsDir, fmt.Sprintf("session_%d.jsonl", id))
}

func newSession(model string, systemMsg string) (*Session, error) {
	session := &Session{
		Id: randomUint(),
		Messages: []types.Message{
			{Role: types.RoleSystem, Content: systemMsg},
		},
		CreatedAt: time.Now(),
		model:     model,
	}
	f, err := os.OpenFile(SessionPath(session.Id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	session.w = f
	return session, nil
}

func (s *Session) Append(msg types.Message) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, msg)
	rec := sessionRecord{Timestamp: time.Now(), Type: msg.Role, Content: msg.Content, ToolCallID: msg.ToolCallID, Name: msg.Name, ToolCalls: msg.ToolCalls, Model: s.model}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal session record: %w", err)
	}
	_, err = s.w.Write(append(line, '\n'))
	if err != nil {
		return fmt.Errorf("write session record: %w", err)
	}
	return s.w.Sync()

}

// SetModel updates the model recorded on subsequent session entries.
func (s *Session) SetModel(model string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.model = model
}

func (s *Session) History() []types.Message {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]types.Message, len(s.Messages))
	copy(out, s.Messages)
	return out
}

func (s *Session) Close() error {
	if s == nil || s.w == nil {
		return nil
	}
	err := s.w.Close()
	s.w = nil
	return err
}

// SetSystemPrompt rewrites the system message in the session history, keeping
// History() consistent when a mode switch swaps the prompt.
func (s *Session) SetSystemPrompt(text string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Messages) > 0 && s.Messages[0].Role == types.RoleSystem {
		s.Messages[0].Content = text
	}
}

// ListSessions summarizes the stored transcripts, newest first. Empty,
// truncated or malformed files are skipped, not reported.
func ListSessions() ([]SessionSummary, error) {
	matches, err := filepath.Glob(filepath.Join(config.SessionsDir, "session_*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	out := make([]SessionSummary, 0, len(matches))
	for _, path := range matches {
		s, ok := readSessionSummary(path)
		if ok {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// readSessionSummary folds a transcript into its summary. It reports false for
// files with nothing to show (missing, empty, or no usable records).
func readSessionSummary(path string) (SessionSummary, bool) {
	var s SessionSummary
	f, err := os.Open(path)
	if err != nil {
		return s, false
	}
	defer f.Close()
	base := filepath.Base(path)
	id, err := sessionIDFromName(base)
	if err != nil {
		return s, false
	}
	s.Id = id
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20) // tool output lines can be long
	for sc.Scan() {
		var rec sessionRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue
		}
		s.Messages++
		if s.CreatedAt.IsZero() {
			s.CreatedAt = rec.Timestamp
		}
		if strings.TrimSpace(rec.Model) != "" {
			s.Model = rec.Model
		}
		if s.Preview == "" && rec.Type == types.RoleUser && strings.TrimSpace(rec.Content) != "" {
			s.Preview = clipPreview(rec.Content, 64)
		}
	}
	if s.Messages == 0 {
		return SessionSummary{}, false
	}
	return s, true
}

// sessionIDFromName extracts the id from "session_<id>.jsonl".
func sessionIDFromName(name string) (uint, error) {
	var id uint
	if _, err := fmt.Sscanf(name, "session_%d.jsonl", &id); err != nil {
		return 0, fmt.Errorf("parse session id from %q: %w", name, err)
	}
	return id, nil
}

func clipPreview(text string, max int) string {
	f := strings.Join(strings.Fields(text), " ")
	if len(f) <= max {
		return f
	}
	return strings.TrimSpace(f[:max]) + "…"
}

// resumeSession reloads a transcript for appending. Records that the API
// contract needs paired are repaired on the way in: legacy transcripts never
// stored tool_calls, so their tool records have no matching call and are
// dropped rather than sent as orphaned tool messages.
func resumeSession(id uint, model string) (*Session, error) {
	path := SessionPath(id)
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open session %d: %w", id, err)
	}
	msgs := []types.Message{{Role: types.RoleSystem, Content: SYSTEM_TEMPLATE}}
	open := make(map[string]bool) // tool-call ids awaiting their result
	var created time.Time
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for sc.Scan() {
		var rec sessionRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue
		}
		if created.IsZero() {
			created = rec.Timestamp
		}
		switch rec.Type {
		case types.RoleUser, types.RoleSystem:
			msgs = append(msgs, types.Message{Role: rec.Type, Content: rec.Content})
		case types.RoleAssistant:
			// Legacy empty assistant records (tool calls were not stored) are
			// noise; skip them instead of replaying blank steps.
			if strings.TrimSpace(rec.Content) == "" && len(rec.ToolCalls) == 0 {
				continue
			}
			msg := types.Message{Role: rec.Type, Content: rec.Content, ToolCalls: rec.ToolCalls}
			open = make(map[string]bool)
			for _, c := range rec.ToolCalls {
				open[c.ID] = true
			}
			msgs = append(msgs, msg)
		case types.RoleTool:
			if !open[rec.ToolCallID] {
				continue
			}
			delete(open, rec.ToolCallID)
			msgs = append(msgs, types.Message{Role: rec.Type, Content: rec.Content, ToolCallID: rec.ToolCallID, Name: rec.Name})
		}
	}
	f.Close()
	if len(msgs) <= 1 {
		return nil, fmt.Errorf("session %d is empty or unreadable", id)
	}
	w, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open session %d for appending: %w", id, err)
	}
	if created.IsZero() {
		created = time.Now()
	}
	return &Session{Id: id, Messages: msgs, CreatedAt: created, model: model, w: w}, nil
}
