package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"stubbs/src/agent"
	"stubbs/src/types"
)

func sessionsTestModel(t *testing.T) (*model, chan inputResult) {
	m := testModel()
	reply := make(chan inputResult, 1)
	m.app = &App{sessionsFn: func() ([]agent.SessionSummary, error) {
		return []agent.SessionSummary{
			{Id: 42, CreatedAt: time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC), Model: "m/a", Preview: "fix the bug", Messages: 9},
			{Id: 7, CreatedAt: time.Date(2024, 4, 1, 10, 0, 0, 0, time.UTC), Model: "m/b", Preview: "write docs", Messages: 3},
		}, nil
	}, interrupt: func() { t.Error("esc in the sessions dialog must not interrupt") }}
	m.pending = &pendingInput{kind: inTask, title: "What do you want to do?", reply: reply}
	m.w, m.h = 100, 30
	m.layout()
	return m, reply
}

// typeKeysDialog feeds runes through handleDialogKey, one KeyMsg per rune,
// the way bubbletea delivers typed keys to the open dialog's filter.
func typeKeysDialog(m *model, s string) {
	for _, r := range s {
		m.handleDialogKey(string(r))
	}
}

func openSessionsDialog(t *testing.T, m *model) {
	t.Helper()
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.status != "loading sessions…" {
		t.Fatalf("status = %q, want the loading state", m.status)
	}
	// The fetch runs off the Update loop; feed its result directly.
	m.Update(sessionsLoadedMsg{sessions: []agent.SessionSummary{
		{Id: 42, CreatedAt: time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC), Model: "m/a", Preview: "fix the bug", Messages: 9},
		{Id: 7, CreatedAt: time.Date(2024, 4, 1, 10, 0, 0, 0, time.UTC), Model: "m/b", Preview: "write docs", Messages: 3},
	}})
	if m.dlg == nil || m.dlg.kind != dlgSessions {
		t.Fatalf("sessionsLoadedMsg should open the sessions dialog, got %+v", m.dlg)
	}
}

func TestSessionsCommandOpensDialog(t *testing.T) {
	m, reply := sessionsTestModel(t)
	openSessionsDialog(t, m)
	if len(reply) != 0 {
		t.Error("opening the picker must not resolve the task prompt")
	}
	view := m.View()
	for _, want := range []string{"resume a previous session", "fix the bug", "9 msgs", "m/a", "1/2"} {
		if !containsPlain(view, want) {
			t.Errorf("view missing %q:\n%s", want, view)
		}
	}
}

func TestSessionsDialogEscKeepsTaskPrompt(t *testing.T) {
	m, reply := sessionsTestModel(t)
	openSessionsDialog(t, m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.dlg != nil {
		t.Fatal("esc should close the dialog")
	}
	if m.pending == nil || m.pending.kind != inTask {
		t.Fatal("esc must leave the task prompt pending")
	}
	if len(reply) != 0 {
		t.Error("esc must not resolve the task prompt")
	}
	if m.ta.Value() != "" {
		t.Errorf("composer should be cleared for the task, got %q", m.ta.Value())
	}
}

func TestSessionsDialogEnterResolvesWithResumeID(t *testing.T) {
	m, reply := sessionsTestModel(t)
	openSessionsDialog(t, m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) // first row: session 42
	if m.dlg != nil {
		t.Fatal("enter should close the dialog")
	}
	if m.pending != nil {
		t.Fatal("enter should resolve the task prompt")
	}
	select {
	case res := <-reply:
		if res.resumeID != 42 {
			t.Fatalf("resumeID = %d, want 42", res.resumeID)
		}
		if res.text != "" {
			t.Errorf("text = %q, want empty", res.text)
		}
	default:
		t.Fatal("the pending task prompt was never resolved")
	}
}

func TestSessionsDialogFilterNarrowsOptions(t *testing.T) {
	m, _ := sessionsTestModel(t)
	openSessionsDialog(t, m)
	// Digits filter the id, letters the label; both must narrow the list.
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("7")})
	if len(m.dlg.options) != 1 || m.dlg.options[0].text != "7" {
		t.Fatalf("filter '7' = %+v, want only session 7", m.dlg.options)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyBackspace})
	if len(m.dlg.options) != 2 {
		t.Fatalf("clearing the filter should restore both rows, got %+v", m.dlg.options)
	}
	typeKeysDialog(m, "docs")
	if len(m.dlg.options) != 1 || m.dlg.options[0].text != "7" {
		t.Fatalf("filter 'docs' = %+v, want only session 7", m.dlg.options)
	}
	typeKeysDialog(m, "zzz")
	if len(m.dlg.options) != 0 {
		t.Fatalf("filter 'docszzz' should match nothing, got %+v", m.dlg.options)
	}
	if view := m.View(); !containsPlain(view, "no matches") {
		t.Error("an empty filtered list should say so")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.pending == nil || m.pending.kind != inTask {
		t.Fatal("enter with no matches must leave the task prompt pending")
	}
}

func TestSessionsDialogSecondRowPicksItsID(t *testing.T) {
	m, reply := sessionsTestModel(t)
	openSessionsDialog(t, m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyDown})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	select {
	case res := <-reply:
		if res.resumeID != 7 {
			t.Fatalf("resumeID = %d, want 7", res.resumeID)
		}
	default:
		t.Fatal("the pending task prompt was never resolved")
	}
}

func TestSessionsListErrorsStayInTaskPrompt(t *testing.T) {
	m := testModel()
	m.app = &App{sessionsFn: func() ([]agent.SessionSummary, error) {
		return nil, errFake
	}}
	reply := make(chan inputResult, 1)
	m.pending = &pendingInput{kind: inTask, title: "task", reply: reply}
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(sessionsLoadedMsg{err: errFake})
	if m.dlg != nil {
		t.Fatal("a failed scan must not open the dialog")
	}
	if !m.statusErr || m.status != "could not load sessions: boom" {
		t.Fatalf("status = %q (err=%v), want the failure message", m.status, m.statusErr)
	}
	if m.pending == nil || m.pending.kind != inTask {
		t.Fatal("the task prompt must stay pending after a failed scan")
	}
	_ = reply
}

func TestSessionsListEmptyShowsStatus(t *testing.T) {
	m := testModel()
	m.app = &App{sessionsFn: func() ([]agent.SessionSummary, error) { return nil, nil }}
	m.pending = &pendingInput{kind: inTask, reply: make(chan inputResult, 1)}
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(sessionsLoadedMsg{})
	if m.dlg != nil {
		t.Fatal("no sessions should not open the dialog")
	}
	if m.status != "no previous sessions" {
		t.Fatalf("status = %q, want %q", m.status, "no previous sessions")
	}
}

func TestSessionsOutsideTaskPromptRejected(t *testing.T) {
	m := testModel()
	m.app = &App{sessionsFn: func() ([]agent.SessionSummary, error) { return nil, nil }}
	m.pending = &pendingInput{kind: inComment, reply: make(chan inputResult, 1)}
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.dlg != nil {
		t.Fatal("/sessions must not open the dialog outside the task prompt")
	}
	if m.status != "/sessions is only available before the first task" {
		t.Fatalf("status = %q, want the availability hint", m.status)
	}
	if m.pending == nil || m.pending.kind != inComment {
		t.Fatal("the pending prompt must stay open")
	}
}

func TestSessionsCommandListedInMenu(t *testing.T) {
	m, _ := sessionsTestModel(t)
	typeKeys(m, "/sess")
	if !m.menu.open || len(m.menu.options) != 1 || m.menu.options[0].name != "/sessions" {
		t.Fatalf("menu = %+v, want only /sessions", m.menu.options)
	}
}

// replayApp builds an App whose prog is a running headless program, so
// ShowResumed's prog.Send calls can be captured. The program quits as soon as
// it receives its first message; Run's return just needs to happen eventually.
func replayApp(t *testing.T) (*App, func() []tea.Msg) {
	t.Helper()
	captured := make(chan tea.Msg, 256)
	p := tea.NewProgram(progSpy{captured: captured}, tea.WithInput(strings.NewReader("")), tea.WithoutRenderer())
	done := make(chan struct{})
	go func() { _, _ = p.Run(); close(done) }()
	// Wait until the program is receiving messages.
	a := &App{prog: p}
	return a, func() []tea.Msg {
		var out []tea.Msg
		for {
			select {
			case msg := <-captured:
				out = append(out, msg)
				continue
			case <-time.After(50 * time.Millisecond):
			case <-done:
				for {
					select {
					case msg := <-captured:
						out = append(out, msg)
						continue
					default:
					}
					break
				}
			}
			break
		}
		return out
	}
}

// progSpy records every message that reaches Update.
type progSpy struct {
	captured chan tea.Msg
}

func (s progSpy) Init() tea.Cmd { return nil }

func (s progSpy) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	select {
	case s.captured <- msg:
	default:
	}
	return s, nil
}

func (s progSpy) View() string { return "" }

func TestSessionsReplayBlocks(t *testing.T) {
	a, collect := replayApp(t)
	a.ShowResumed(42, []types.Message{
		{Role: types.RoleUser, Content: "task one"},
		{Role: types.RoleAssistant, Content: "step", ToolCalls: []types.ToolCall{
			{ID: "c", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}},
		},
		{Role: types.RoleTool, Content: "out", ToolCallID: "c", Name: "bash"},
		{Role: types.RoleSystem, Content: "hidden"},
	})
	msgs := collect()
	var got []block
	for _, msg := range msgs {
		if bm, ok := msg.(blockMsg); ok {
			got = append(got, bm.b)
		}
	}
	if len(got) != 4 { // info + user + assistant + tool; system is skipped
		t.Fatalf("replay sent %d blocks, want 4: %T", len(got), msgs)
	}
	if ib, ok := got[0].(infoBlock); !ok || !strings.Contains(ib.text, "resumed session 42") {
		t.Errorf("first block should announce the resume, got %#v", got[0])
	}
	ab, ok := got[2].(assistantBlock)
	if !ok {
		t.Fatalf("third block should be the assistant, got %#v", got[2])
	}
	if len(ab.calls) != 1 || ab.calls[0] != "ls" {
		t.Errorf("assistant replay should carry its calls, got %#v", ab)
	}
	if !ab.replayed {
		t.Errorf("replayed assistant blocks must be marked as history")
	}
}

func TestSessionsReplayTruncates(t *testing.T) {
	a, collect := replayApp(t)
	msgs := make([]types.Message, maxReplayMessages+10)
	for i := range msgs {
		msgs[i] = types.Message{Role: types.RoleUser, Content: "m"}
	}
	a.ShowResumed(1, msgs)
	var n int
	var first string
	for _, msg := range collect() {
		if bm, ok := msg.(blockMsg); ok {
			n++
			if ib, ok := bm.b.(infoBlock); ok {
				first = ib.text
			}
		}
	}
	if n != maxReplayMessages+1 { // replayed blocks + the "showing last N" info line
		t.Fatalf("replay sent %d blocks, want %d + info", n, maxReplayMessages)
	}
	if !strings.Contains(first, "showing last") {
		t.Errorf("truncated replay should say so, got %q", first)
	}
}

// containsPlain checks the visible text of a rendered view, ignoring ANSI.
func containsPlain(view, want string) bool {
	return strings.Contains(ansi.Strip(view), want)
}

func TestSessionsStaleResultIgnoredAfterInterrupt(t *testing.T) {
	m, reply := sessionsTestModel(t)
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) // starts the scan
	// The user interrupts while the scan is in flight: esc resolves the
	// inTask prompt as interrupted, so no prompt is pending when the
	// (slow) scan result lands.
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.pending != nil {
		t.Fatal("esc should resolve the pending task prompt")
	}
	select {
	case res := <-reply:
		if !res.interrupted {
			t.Fatalf("esc should interrupt the task prompt, got %+v", res)
		}
	default:
		t.Fatal("esc should have resolved the reply channel")
	}
	m.Update(sessionsLoadedMsg{sessions: []agent.SessionSummary{
		{Id: 1, CreatedAt: time.Now(), Messages: 1},
	}})
	if m.dlg != nil {
		t.Fatal("a scan result must not open the picker once the prompt is gone")
	}
}

func TestSessionsSubmitWhileLoadingIgnored(t *testing.T) {
	m, reply := sessionsTestModel(t)
	typeKeys(m, "/sessions")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) // scan in flight
	if !m.loadingSessions {
		t.Fatal("the scan should raise the loading flag")
	}
	typeKeys(m, "hello")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if len(reply) != 0 {
		t.Error("submitting while the scan is in flight must not resolve the prompt")
	}
	if m.pending == nil {
		t.Fatal("the task prompt must stay pending through the scan")
	}
}

// errFake is a sentinel error for handler stubs.
var errFake = &stubError{}

type stubError struct{}

func (e *stubError) Error() string { return "boom" }
