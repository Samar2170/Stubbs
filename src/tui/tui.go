package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/atotto/clipboard"
	"github.com/aymanbagabas/go-osc52/v2"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"stubbs/src/agent"
	"stubbs/src/types"
)

type inputKind int

const (
	inConfirm inputKind = iota
	inCommand
	inComment
	inExit
	inTask
	inLimits
	inReject
	inPlan
)

type inputResult struct {
	text        string
	resumeID    uint // /sessions: resume this stored session instead of a new task
	interrupted bool // ctrl-c while this prompt was pending
	aborted     bool // ctrl-c at comment/limits/reject prompt: abort the run
	cancelled   bool // "q" at the limits prompt: end the run
}

type pendingInput struct {
	kind  inputKind
	title string
	reply chan inputResult
}

type blockMsg struct{ b block }
type statusMsg string
type copiedMsg int
type headerMsg struct {
	steps int
	cost  float32
}
type modeMsg agent.Mode
type inputReqMsg struct {
	kind     inputKind
	title    string
	commands []string
	plan     string // plan text for inPlan
	reply    chan inputResult
}
type limitsReqMsg struct {
	curSteps, stepLimit int
	curCost, costLimit  float32
	reply               chan inputResult
}
type doneMsg struct {
	summary string
	ok      bool
}
type autoQuitMsg struct{}

// ModelChoice is a selectable entry from the provider's model catalog.
type ModelChoice struct {
	ID   string
	Name string
}

type modelMsg string
type modelsLoadedMsg struct {
	models []ModelChoice
	err    error
}
type sessionsLoadedMsg struct {
	sessions []agent.SessionSummary
	err      error
}
type modelSwitchedMsg struct {
	id  string
	err error
}
type repoMapMsg struct {
	err error
}

const idlePlaceholder = "Type here…  @ to attach a file  (/h for help)"

// MemoryHandlers wires the /remember, /forget, /memory and /map commands.
type MemoryHandlers struct {
	Remember func(text string) error
	Forget   func(query string) (int, error)
	List     func() ([]string, error)
	Map      func() error
}

type Options struct {
	Model    string
	AutoQuit bool
	Theme    string
	Mode     agent.Mode
	// Workdir is the root scanned by the @ file/dir picker and the root that
	// mention paths are resolved against. Empty means the current directory.
	Workdir string
	// ReadSecrets allows the @ picker to attach .env-style files.
	ReadSecrets bool
}

// App implements agent.UI on top of a full-screen Bubble Tea program.
// Ask* methods block on a reply channel that the Update loop resolves.
type App struct {
	prog       *tea.Program
	interrupt  func()
	modelsFn   func() ([]ModelChoice, error)
	switchFn   func(id string) error
	modeFn     func(agent.Mode)
	sessionsFn func() ([]agent.SessionSummary, error)
	memory     *MemoryHandlers
	autoQuit   bool
	closed     chan struct{}
	closeOnce  sync.Once
}

func New(opts Options) *App {
	m := &model{
		opts:        opts,
		st:          newStyles(loadTheme(opts.Theme)),
		mode:        opts.Mode,
		showTools:   true,
		selAnchor:   -1,
		selHead:     -1,
		workdir:     opts.Workdir,
		readSecrets: opts.ReadSecrets,
	}
	m.vp = viewport.New(80, 24)
	m.ta = newTextarea()
	m.sp = spinner.New(spinner.WithSpinner(spinner.MiniDot))
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	a := &App{prog: p, autoQuit: opts.AutoQuit, closed: make(chan struct{})}
	m.app = a
	return a
}

// SetInterrupt wires Ctrl-C to the agent (call after the agent is built).
func (a *App) SetInterrupt(f func()) { a.interrupt = f }

// SetSessionsHandler wires the transcript scan used by the /sessions picker.
func (a *App) SetSessionsHandler(fn func() ([]agent.SessionSummary, error)) { a.sessionsFn = fn }

// SetModelHandlers wires the model catalog fetch and the switch callbacks used
// by the /models picker.
func (a *App) SetModelHandlers(fetch func() ([]ModelChoice, error), switchTo func(string) error) {
	a.modelsFn = fetch
	a.switchFn = switchTo
}

// SetMemoryHandlers wires the callbacks used by the /remember, /forget and
// /memory commands.
func (a *App) SetMemoryHandlers(h MemoryHandlers) { a.memory = &h }

// SetModeHandler wires the callback used when the user submits a bare mode
// command (/u /c /y /p) at the task composer: the agent switches mode and the
// composer keeps asking for the task instead of sending the command to the
// model.
func (a *App) SetModeHandler(f func(agent.Mode)) { a.modeFn = f }

// Run runs the TUI until the user quits. When it returns, any prompt that is
// still waiting for an answer is released so the agent goroutine can stop.
func (a *App) Run() error {
	_, err := a.prog.Run()
	a.closeOnce.Do(func() { close(a.closed) })
	return err
}

// Quit asks the TUI to stop; safe to call from any goroutine.
func (a *App) Quit() { a.prog.Quit() }

// AwaitTask blocks until the user submits the initial task. It also returns
// the stored session id when the user picked one to resume via /sessions
// instead of typing a task.
func (a *App) AwaitTask() (task string, resumeID uint, err error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(inputReqMsg{kind: inTask, title: "What do you want to do?", reply: reply})
	var res inputResult
	select {
	case res = <-reply:
	case <-a.closed:
		return "", 0, agent.ErrInterrupted
	}
	switch {
	case res.aborted:
		return "", 0, agent.ErrAborted
	case res.interrupted:
		return "", 0, agent.ErrInterrupted
	}
	return res.text, res.resumeID, nil
}

// ShowUser displays a user message in the transcript (e.g. a task passed on
// the command line). Messages typed in the TUI are echoed automatically.
func (a *App) ShowUser(text string) {
	a.prog.Send(blockMsg{userBlock{text: text}})
}

// maxReplayMessages caps how much of a resumed session is replayed into the
// transcript; the full history still goes to the model.
const maxReplayMessages = 50

// ShowResumed replays the tail of a resumed session so the user can see where
// the conversation picks up. Blocks are marked as history: no fake step
// headers, and tool output starts collapsed.
func (a *App) ShowResumed(id uint, msgs []types.Message) {
	shown := msgs
	if len(shown) > maxReplayMessages {
		shown = shown[len(shown)-maxReplayMessages:]
		a.prog.Send(blockMsg{infoBlock{text: fmt.Sprintf(
			"resumed session %d · %d messages (showing last %d)", id, len(msgs), len(shown))}})
	} else {
		a.prog.Send(blockMsg{infoBlock{text: fmt.Sprintf("resumed session %d · %d messages", id, len(msgs))}})
	}
	for _, msg := range shown {
		switch msg.Role {
		case types.RoleUser:
			a.prog.Send(blockMsg{userBlock{text: msg.Content}})
		case types.RoleAssistant:
			calls := make([]string, len(msg.ToolCalls))
			for i, call := range msg.ToolCalls {
				calls[i] = agent.CommandOf(call)
			}
			a.prog.Send(blockMsg{assistantBlock{content: msg.Content, calls: calls, replayed: true}})
		case types.RoleTool:
			a.prog.Send(blockMsg{toolBlock{
				name: msg.Name,
				cmd:  msg.Name,
				out:  types.ExecutionOutput{Output: msg.Content},
			}})
		}
	}
}

// Finish reports the run outcome and lets the user quit with ctrl-c.
func (a *App) Finish(submission string, err error) {
	summary, ok := finishSummary(err)
	a.prog.Send(doneMsg{summary: summary, ok: ok})
	if a.autoQuit {
		a.prog.Send(autoQuitMsg{})
	}
}

func finishSummary(err error) (string, bool) {
	switch {
	case err == nil:
		return "Run complete.", true
	case errors.Is(err, agent.ErrAborted):
		return "Run aborted by user.", false
	case errors.Is(err, agent.ErrInterrupted):
		return "Run interrupted.", false
	case errors.Is(err, agent.ErrLimitsExceeded):
		return "Run ended: limits exceeded.", false
	case errors.Is(err, context.Canceled):
		return "Run canceled.", false
	default:
		return "Run failed: " + err.Error(), false
	}
}

func (a *App) ask(kind inputKind, title string) (string, error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(inputReqMsg{kind: kind, title: title, reply: reply})
	var res inputResult
	select {
	case res = <-reply:
	case <-a.closed:
		return "", agent.ErrInterrupted
	}
	switch {
	case res.aborted:
		return "", agent.ErrAborted
	case res.interrupted:
		return "", agent.ErrInterrupted
	}
	return res.text, nil
}

func (a *App) Info(format string, args ...any) {
	a.prog.Send(blockMsg{infoBlock{text: fmt.Sprintf(format, args...)}})
}

func (a *App) Assistant(step int, cost float32, msg types.Message) {
	a.prog.Send(headerMsg{steps: step, cost: cost})
	calls := make([]string, len(msg.ToolCalls))
	for i, call := range msg.ToolCalls {
		calls[i] = agent.CommandOf(call)
	}
	a.prog.Send(blockMsg{assistantBlock{
		step:    step,
		cost:    cost,
		content: msg.Content,
		calls:   calls,
	}})
}

func (a *App) Observation(call types.ToolCall, out types.ExecutionOutput) {
	a.prog.Send(blockMsg{toolBlock{
		name:     call.Function.Name,
		cmd:      agent.CommandOf(call),
		out:      out,
		expanded: true,
	}})
}

func (a *App) Status(text string) { a.prog.Send(statusMsg(text)) }

func (a *App) ModeChanged(m agent.Mode) { a.prog.Send(modeMsg(m)) }

func (a *App) ModelChanged(model string) { a.prog.Send(modelMsg(model)) }

func (a *App) AskConfirm(commands []string) (string, error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(inputReqMsg{kind: inConfirm, commands: commands, reply: reply})
	return a.await(reply)
}

func (a *App) AskExit() (string, error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(inputReqMsg{kind: inExit, reply: reply})
	return a.await(reply)
}

// AskPlan presents the plan-review dialog and returns the chosen option
// text: "" approves the plan (confirm mode), "/y" approves and switches to
// yolo, "/u" switches to human mode, free text is feedback for the plan.
func (a *App) AskPlan(plan string) (string, error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(inputReqMsg{kind: inPlan, plan: plan, reply: reply})
	return a.await(reply)
}

func (a *App) await(reply chan inputResult) (string, error) {
	var res inputResult
	select {
	case res = <-reply:
	case <-a.closed:
		return "", agent.ErrInterrupted
	}
	switch {
	case res.aborted:
		return "", agent.ErrAborted
	case res.interrupted:
		return "", agent.ErrInterrupted
	}
	return res.text, nil
}

func (a *App) AskCommand() (string, error) { return a.ask(inCommand, "Your command") }

func (a *App) AskComment() (string, error) {
	return a.ask(inComment, "Comment (ctrl-c again to abort)")
}

func (a *App) AskNewLimits(curSteps, stepLimit int, curCost, costLimit float32) (int, float32, bool, error) {
	reply := make(chan inputResult, 1)
	a.prog.Send(limitsReqMsg{
		curSteps: curSteps, stepLimit: stepLimit,
		curCost: curCost, costLimit: costLimit,
		reply: reply,
	})
	var res inputResult
	select {
	case res = <-reply:
	case <-a.closed:
		return 0, 0, false, agent.ErrAborted
	}
	if res.aborted || res.interrupted {
		return 0, 0, false, agent.ErrAborted
	}
	if res.cancelled {
		return 0, 0, false, nil
	}
	fields := strings.Fields(res.text)
	if len(fields) != 2 {
		return 0, 0, false, nil
	}
	steps, err1 := strconv.Atoi(fields[0])
	cost, err2 := strconv.ParseFloat(fields[1], 32)
	if err1 != nil || err2 != nil || steps <= 0 || cost < 0 {
		return 0, 0, false, nil
	}
	return steps, float32(cost), true, nil
}

// --- bubbletea model ---

// tLine is one rendered transcript line: the styled version for display and
// its plain text for selection/copy.
type tLine struct {
	plain string
	ansi  string
}

type model struct {
	opts        Options
	app         *App
	st          styles
	w, h        int
	inputH      int
	headerH     int // rows the header occupies
	statusRows  int // rows budgeted to the status line
	pendingRows int // rows budgeted to the pending prompt
	blocks      []block
	rows        []int // cumulative transcript line count per block
	tLines      []tLine
	selAnchor   int // selection anchor line (-1 = no selection)
	selHead     int // selection head line
	// selAnchorCol and selHeadCol are display-cell columns within the anchor
	// and head lines; they turn line-granularity selection into exact spans.
	selAnchorCol    int
	selHeadCol      int
	selecting       bool
	moved           bool // drag moved since the press (distinguishes a click)
	stick           bool // follow the bottom of the transcript
	showTools       bool // global expand/collapse for tool output (start expanded)
	dirty           bool
	vp              viewport.Model
	ta              textarea.Model
	sp              spinner.Model
	status          string
	statusErr       bool
	working         bool
	doneOk          bool
	mode            agent.Mode
	steps           int
	cost            float32
	pending         *pendingInput
	menu            commandMenu
	dlg             *dialog
	expanded        bool
	done            bool
	loadingSessions bool // /sessions scan in flight; swallows submits

	workdir       string
	readSecrets   bool
	mention       *mention
	mentionCache  []mentionEntry
	mentionLoaded bool
}

func newTextarea() textarea.Model {
	ta := textarea.New()
	ta.Placeholder = idlePlaceholder
	ta.Prompt = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	// bubbles paints the cursor line with a black background by default, which
	// shows through as a dark band over the text being typed. Drop it.
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle()
	ta.SetWidth(80)
	ta.SetHeight(1)
	ta.Focus()
	return ta
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.sp.Tick)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.debugEvent(msg)
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.layout()
		return m, nil

	case blockMsg:
		m.appendBlock(msg.b)
		return m, nil

	case statusMsg:
		m.status = string(msg)
		m.statusErr = false
		m.working = true
		return m, nil

	case headerMsg:
		m.steps, m.cost = msg.steps, msg.cost
		return m, nil

	case modeMsg:
		m.mode = agent.Mode(msg)
		return m, nil

	case modelMsg:
		m.opts.Model = string(msg)
		return m, nil

	case modelsLoadedMsg:
		m.working = false
		if msg.err != nil {
			m.statusErr = true
			m.status = "could not load models: " + msg.err.Error()
			return m, nil
		}
		if len(msg.models) == 0 {
			m.statusErr = true
			m.status = "no models available"
			return m, nil
		}
		m.status = ""
		m.statusErr = false
		m.dlg = newModelsDialog(msg.models)
		m.layout()
		return m, nil

	case modelSwitchedMsg:
		m.working = false
		if msg.err != nil {
			m.statusErr = true
			m.status = "switch failed: " + msg.err.Error()
			return m, nil
		}
		m.statusErr = false
		m.status = "model: " + msg.id
		return m, nil

	case sessionsLoadedMsg:
		m.working = false
		m.loadingSessions = false
		if m.pending == nil || m.pending.kind != inTask {
			return m, nil // the prompt went away while scanning; drop the result
		}
		if msg.err != nil {
			m.statusErr = true
			m.status = "could not load sessions: " + msg.err.Error()
			return m, nil
		}
		if len(msg.sessions) == 0 {
			m.status = "no previous sessions"
			return m, nil
		}
		m.status = ""
		m.statusErr = false
		m.dlg = newSessionsDialog(msg.sessions)
		m.layout()
		return m, nil

	case repoMapMsg:
		m.working = false
		if msg.err != nil {
			m.statusErr = true
			m.status = "repo map failed: " + msg.err.Error()
			return m, nil
		}
		m.statusErr = false
		m.status = "repository map updated"
		return m, nil

	case inputReqMsg:
		m.working = false
		m.menu.close()
		switch msg.kind {
		case inConfirm, inExit, inPlan:
			d := &dialog{reply: msg.reply}
			switch msg.kind {
			case inConfirm:
				d.kind, d.commands, d.options = dlgConfirm, msg.commands, confirmOptions()
			case inExit:
				d.kind, d.options = dlgExit, exitOptions()
			case inPlan:
				d.kind, d.plan, d.options = dlgPlan, msg.plan, planOptions()
			}
			m.dlg = d
			m.layout()
			return m, nil
		}
		m.pending = &pendingInput{kind: msg.kind, title: msg.title, reply: msg.reply}
		m.ta.Placeholder = m.placeholderFor(msg.kind)
		m.ta.Reset()
		m.ta.Focus()
		return m, textarea.Blink

	case limitsReqMsg:
		m.working = false
		m.pending = &pendingInput{kind: inLimits, title: "Raise limits", reply: msg.reply}
		m.menu.close()
		m.ta.Placeholder = fmt.Sprintf("new limits, e.g. '%d %.2f'  ·  q ends the run", msg.stepLimit, msg.costLimit)
		m.ta.Reset()
		m.ta.Focus()
		return m, textarea.Blink

	case doneMsg:
		m.done = true
		m.working = false
		m.pending = nil
		m.dlg = nil
		m.closeMention()
		m.status = msg.summary + " — ctrl+c or esc to quit"
		m.doneOk = msg.ok
		m.statusErr = !msg.ok
		m.menu.close()
		m.ta.Reset()
		m.ta.Blur()
		m.layout()
		if msg.ok {
			m.appendBlock(okBlock{text: msg.summary})
		} else {
			m.appendBlock(errorBlock{text: msg.summary})
		}
		return m, nil

	case autoQuitMsg:
		return m, tea.Quit

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case copiedMsg:
		m.working = false
		m.status = fmt.Sprintf("copied %d line%s to clipboard", int(msg), pluralLines(int(msg)))
		return m, nil

	case tea.MouseMsg:
		m.debugMouse(msg)
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		if cp := m.handleMouse(msg); cp != nil {
			cmd = tea.Batch(cmd, cp)
		}
		m.updateFollow()
		return m, cmd

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	var cmds []tea.Cmd
	if m.dlg == nil {
		cmds = append(cmds, m.updateTA(msg))
	}
	var cmd tea.Cmd
	m.vp, cmd = m.vp.Update(msg)
	cmds = append(cmds, cmd)
	m.updateFollow()
	return m, tea.Batch(cmds...)
}

// updateFollow re-enables auto-follow when a scroll lands at the bottom and
// suspends it while the user is reading history.
func (m *model) updateFollow() {
	m.stick = m.vp.AtBottom()
}

// debugEvent logs a message entering Update (type plus the fields that
// matter) to the file given by STUBBS_DEBUG_MOUSE. MouseMsg is skipped here:
// the mouse case in Update logs it with the full geometry. It exists to
// diagnose real-terminal mouse problems that tests cannot reproduce;
// unset, it costs nothing.
func (m *model) debugEvent(msg tea.Msg) {
	path := os.Getenv("STUBBS_DEBUG_MOUSE")
	if path == "" {
		return
	}
	if _, ok := msg.(tea.MouseMsg); ok {
		return
	}
	line := fmt.Sprintf("msg %T", msg)
	if km, ok := msg.(tea.KeyMsg); ok {
		line += fmt.Sprintf(" key=%q", km.String())
	}
	debugLine(path, line)
}

// debugMouse logs the decoded mouse event plus the viewport geometry that
// hit-testing depends on.
func (m *model) debugMouse(msg tea.MouseMsg) {
	path := os.Getenv("STUBBS_DEBUG_MOUSE")
	if path == "" {
		return
	}
	debugLine(path, fmt.Sprintf("mouse x=%d y=%d action=%v button=%v type=%v | headerH=%d vpH=%d vpW=%d yOff=%d lines=%d selecting=%v moved=%v",
		msg.X, msg.Y, msg.Action, msg.Button, msg.Type,
		m.headerH, m.vp.Height, m.vp.Width, m.vp.YOffset, len(m.tLines), m.selecting, m.moved))
}

// debugLine appends one line to the debug file, ignoring I/O errors.
func debugLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func (m *model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selAnchor >= 0 {
		if path := os.Getenv("STUBBS_DEBUG_MOUSE"); path != "" {
			debugLine(path, fmt.Sprintf("clearSelection from handleKey key=%q", msg.String()))
		}
		m.clearSelection()
	}
	if m.dlg != nil {
		return m.handleDialogKey(msg.String())
	}
	if m.menu.open {
		switch msg.String() {
		case "up", "ctrl+p":
			m.menu.move(-1)
			return m, nil
		case "down", "ctrl+n":
			m.menu.move(1)
			return m, nil
		case "tab":
			return m, m.acceptCommand(false)
		case "enter":
			return m, m.acceptCommand(true)
		case "esc":
			m.menu.close()
			m.layout()
			return m, nil
		}
	}
	// The @ picker owns keys while it is open: arrows navigate, enter/tab
	// accept, esc cancels, and ordinary runes extend the filter query.
	if m.mention != nil && m.mention.active {
		if handled, cmd := m.handleMentionKey(msg); handled {
			return m, cmd
		}
	}
	switch msg.String() {
	case "ctrl+c":
		if m.done {
			return m, tea.Quit
		}
		return m.interruptKey()

	case "esc":
		if m.done {
			return m, tea.Quit
		}
		return m.interruptKey()

	case "ctrl+o":
		m.showTools = !m.showTools
		for i, b := range m.blocks {
			if tb, ok := b.(toolBlock); ok {
				tb.expanded = m.showTools
				m.blocks[i] = tb
			}
		}
		m.dirty = true
		return m, nil

	case "ctrl+e":
		m.expanded = !m.expanded
		m.layout()
		return m, nil

	case "pgup":
		m.vp.PageUp()
		m.updateFollow()
		return m, nil

	case "pgdown":
		m.vp.PageDown()
		m.updateFollow()
		return m, nil

	case "enter":
		if m.pending != nil {
			return m, m.submitPending()
		}
		if !m.done {
			m.status = "agent is busy — ctrl-c interrupts"
		}
		return m, nil
	}

	// Typing "@" at a word boundary opens the file/directory picker. The
	// "@" is inserted into the composer first so the token is visible even
	// if the user dismisses the popup without choosing.
	if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && msg.Runes[0] == '@' && m.canMention() && m.atMentionBoundary() {
		cmd := m.updateTA(msg)
		m.startMention()
		return m, cmd
	}

	return m, m.updateTA(msg)
}

// updateTA forwards msg to the composer and re-lays out the view when the
// content grows or shrinks, so the box keeps the cursor visible.
func (m *model) updateTA(msg tea.Msg) tea.Cmd {
	before := m.desiredInputH()
	menuBefore := m.menuHeight()
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	m.syncMenu()
	if m.desiredInputH() != before || m.menuHeight() != menuBefore {
		m.layout()
	}
	return cmd
}

func (m *model) handleDialogKey(key string) (tea.Model, tea.Cmd) {
	d := m.dlg
	if d.paged() {
		switch key {
		case "ctrl+c":
			if m.done {
				return m, tea.Quit
			}
			m.dlg = nil
			m.layout()
			return m, nil
		case "esc":
			m.dlg = nil
			m.layout()
			return m, nil
		case "up", "shift+tab":
			if n := len(d.options); n > 0 {
				d.selected = (d.selected + n - 1) % n
			}
			return m, nil
		case "down", "tab":
			if n := len(d.options); n > 0 {
				d.selected = (d.selected + 1) % n
			}
			return m, nil
		case "enter":
			return m, m.pickDialogOption()
		case "pgup":
			m.vp.PageUp()
			m.updateFollow()
			return m, nil
		case "pgdown":
			m.vp.PageDown()
			m.updateFollow()
			return m, nil
		case "backspace":
			if d.filter != "" {
				d.filter = d.filter[:len(d.filter)-1]
				d.applyFilter()
			}
			return m, nil
		default:
			if r := []rune(key); len(r) == 1 && r[0] >= 0x20 {
				d.filter += key
				d.applyFilter()
			}
			return m, nil
		}
	}
	switch key {
	case "ctrl+c":
		if m.done {
			return m, tea.Quit
		}
		if d.reply != nil {
			m.resolveReply(d.reply, inputResult{interrupted: true})
		} else {
			m.dlg = nil
		}
		return m, nil

	case "esc":
		switch d.kind {
		case dlgHelp:
			m.dlg = nil
		case dlgConfirm:
			m.swapComposer(inReject, "Rejecting — what went wrong?", "what should the agent do instead? · ctrl-c=abort")
		case dlgPlan:
			// esc keeps the plan on the table but interrupts, so the user
			// can say what to do next (abort with ctrl-c).
			m.resolveReply(d.reply, inputResult{interrupted: true})
		default: // exit: esc finishes
			m.resolveReply(d.reply, inputResult{})
		}
		return m, nil

	case "up", "k":
		d.selected = (d.selected + len(d.options) - 1) % len(d.options)
		return m, nil

	case "pgup":
		m.vp.PageUp()
		m.updateFollow()
		return m, nil

	case "pgdown":
		m.vp.PageDown()
		m.updateFollow()
		return m, nil

	case "down", "j", "tab":
		d.selected = (d.selected + 1) % len(d.options)
		return m, nil

	case "enter":
		if d.kind == dlgHelp {
			m.dlg = nil
			return m, nil
		}
		return m, m.pickDialogOption()

	case "y":
		if d.kind != dlgHelp {
			d.selected = 0
			return m, m.pickDialogOption()
		}
		return m, nil

	case "n":
		switch d.kind {
		case dlgExit:
			d.selected = 1
		case dlgPlan:
			d.selected = 2 // give feedback
		default:
			return m, nil
		}
		return m, m.pickDialogOption()

	case "h":
		switch d.kind {
		case dlgExit:
			d.selected = 2
		case dlgPlan:
			d.selected = 3 // switch to human mode
		default:
			return m, nil
		}
		return m, m.pickDialogOption()

	case "q":
		if d.kind == dlgHelp {
			m.dlg = nil
		}
		return m, nil
	}
	return m, nil // the modal swallows everything else
}

func (m *model) pickDialogOption() tea.Cmd {
	d := m.dlg
	if d == nil {
		return nil
	}
	if d.selected >= len(d.options) {
		d.selected = 0
	}
	if len(d.options) == 0 {
		return nil
	}
	o := d.options[d.selected]
	if d.kind == dlgModels {
		return m.switchModel(o.text)
	}
	if d.kind == dlgSessions {
		id, err := strconv.ParseUint(strings.TrimSpace(o.text), 10, 64)
		if err != nil {
			m.statusErr = true
			m.status = "bad session id: " + o.text
			return nil
		}
		m.dlg = nil
		m.resolve(inputResult{resumeID: uint(id)})
		return nil
	}
	switch o.action {
	case dlgReject:
		title, ph := "Rejecting — what went wrong?", m.placeholderFor(inReject)
		if d.kind == dlgPlan {
			title, ph = "Give feedback on the plan", "what should change in the plan? · ctrl-c=abort"
		}
		m.swapComposer(inReject, title, ph)
	case dlgNewTask:
		m.swapComposer(inTask, "New task", m.placeholderFor(inTask))
	default:
		m.resolveReply(d.reply, inputResult{text: o.text})
	}
	return nil
}

// switchModel asks the app to switch (and persist) the active model. It runs
// off the Update loop so the blocking call and the resulting UI notification
// cannot deadlock the tea program.
func (m *model) switchModel(id string) tea.Cmd {
	if id == "" {
		return nil
	}
	m.dlg = nil
	m.working = true
	m.statusErr = false
	m.status = "switching to " + id + "…"
	m.layout()
	app := m.app
	return func() tea.Msg {
		if app == nil || app.switchFn == nil {
			return modelSwitchedMsg{id: id, err: errors.New("model switching is not wired up")}
		}
		if err := app.switchFn(id); err != nil {
			return modelSwitchedMsg{id: id, err: err}
		}
		return modelSwitchedMsg{id: id}
	}
}

// loadSessions scans the stored transcripts off the Update loop.
func (m *model) loadSessions() tea.Cmd {
	app := m.app
	return func() tea.Msg {
		if app == nil || app.sessionsFn == nil {
			return sessionsLoadedMsg{err: errors.New("sessions are not wired up")}
		}
		sessions, err := app.sessionsFn()
		return sessionsLoadedMsg{sessions: sessions, err: err}
	}
}

// loadModels fetches the provider's model catalog off the Update loop.
func (m *model) loadModels() tea.Cmd {
	app := m.app
	return func() tea.Msg {
		if app == nil || app.modelsFn == nil {
			return modelsLoadedMsg{err: errors.New("model list is not wired up")}
		}
		models, err := app.modelsFn()
		return modelsLoadedMsg{models: models, err: err}
	}
}

// switchAgentMode switches the agent's interaction mode. It runs off the
// Update loop because the callback notifies the UI (mode badge, info lines)
// via prog.Send, which blocks until the event loop is free to receive.
func (m *model) switchAgentMode(mode agent.Mode) tea.Cmd {
	app := m.app
	return func() tea.Msg {
		if app != nil && app.modeFn != nil {
			app.modeFn(mode)
		}
		return nil
	}
}

func (m *model) generateRepoMap() tea.Cmd {
	app := m.app
	return func() tea.Msg {
		if app == nil || app.memory == nil || app.memory.Map == nil {
			return repoMapMsg{err: errors.New("repo map is not wired up")}
		}
		return repoMapMsg{err: app.memory.Map()}
	}
}

func (m *model) memoryCommand(text string) (tea.Cmd, bool) {
	if m.app == nil || m.app.memory == nil {
		return nil, false
	}
	h := m.app.memory
	switch {
	case text == "/map":
		if h.Map == nil {
			m.statusErr = true
			m.status = "repo map is not wired up"
			return nil, true
		}
		m.statusErr = false
		m.working = true
		m.status = "generating repository map…"
		m.layout()
		return m.generateRepoMap(), true
	case text == "/memory":
		if h.List == nil {
			m.statusErr = true
			m.status = "memory is not wired up"
			return nil, true
		}
		items, err := h.List()
		if err != nil {
			m.statusErr = true
			m.status = "memory: " + err.Error()
			return nil, true
		}
		m.statusErr = false
		if len(items) == 0 {
			m.status = "memory is empty"
			return nil, true
		}
		// The listing can be long, so it goes into the scrollable transcript
		// where each entry wraps; the status stays short so it does not crowd
		// out the composer.
		m.status = fmt.Sprintf("%d memories", len(items))
		m.appendBlock(infoBlock{text: fmt.Sprintf("%d memories:\n%s", len(items), strings.Join(items, "\n"))})
		return nil, true
	case strings.HasPrefix(text, "/remember"):
		body := strings.TrimSpace(strings.TrimPrefix(text, "/remember"))
		if body == "" {
			m.statusErr = true
			m.status = "usage: /remember <text>"
			return nil, true
		}
		if h.Remember == nil {
			m.statusErr = true
			m.status = "memory is not wired up"
			return nil, true
		}
		if err := h.Remember(body); err != nil {
			m.statusErr = true
			m.status = "memory: " + err.Error()
			return nil, true
		}
		m.statusErr = false
		m.status = "remembered"
		return nil, true
	case strings.HasPrefix(text, "/forget"):
		query := strings.TrimSpace(strings.TrimPrefix(text, "/forget"))
		if query == "" {
			m.statusErr = true
			m.status = "usage: /forget <id or query>"
			return nil, true
		}
		if h.Forget == nil {
			m.statusErr = true
			m.status = "memory is not wired up"
			return nil, true
		}
		n, err := h.Forget(query)
		if err != nil {
			m.statusErr = true
			m.status = "memory: " + err.Error()
			return nil, true
		}
		m.statusErr = false
		m.status = fmt.Sprintf("forgot %d memory entries", n)
		return nil, true
	}
	return nil, false
}

// swapComposer turns the active dialog into a composer prompt that answers
// the same pending request.
func (m *model) swapComposer(kind inputKind, title string, placeholder string) {
	m.pending = &pendingInput{kind: kind, title: title, reply: m.dlg.reply}
	m.dlg = nil
	m.menu.close()
	m.closeMention()
	m.ta.Reset()
	m.ta.Placeholder = placeholder
	m.ta.Focus()
	m.layout()
}

func (m *model) interruptKey() (tea.Model, tea.Cmd) {
	if m.pending != nil {
		res := inputResult{interrupted: true}
		switch m.pending.kind {
		case inComment, inLimits, inReject:
			res = inputResult{aborted: true}
		}
		m.resolve(res)
		return m, nil
	}
	if m.app != nil && m.app.interrupt != nil {
		m.app.interrupt()
		m.status = "interrupting — tell the agent what happened…"
		m.working = true
	}
	return m, nil
}

func (m *model) submitPending() tea.Cmd {
	m.closeMention()
	text := m.ta.Value()
	if m.pending.kind == inLimits {
		trimmed := strings.TrimSpace(text)
		if strings.EqualFold(trimmed, "q") {
			m.resolve(inputResult{cancelled: true})
			return nil
		}
		fields := strings.Fields(trimmed)
		steps, err1 := fieldInt(fields, 0)
		cost, err2 := fieldFloat(fields, 1)
		if err1 != nil || err2 != nil || steps <= 0 || cost < 0 {
			m.ta.Reset()
			m.statusErr = true
			m.status = "enter '<steps> <cost>' (e.g. '24 5'), or q to end the run"
			return nil
		}
		m.resolve(inputResult{text: fmt.Sprintf("%d %v", steps, cost)})
		return nil
	}
	trimmedText := strings.TrimSpace(text)
	// A /sessions scan is in flight; submitting now would resolve the task
	// prompt (an empty one aborts the run) before the picker even opens.
	if m.loadingSessions {
		return nil
	}
	// TUI-side: /m just expands the (already multiline) input box.
	if trimmedText == "/m" {
		m.expanded = true
		m.layout()
		m.ta.Reset()
		m.syncMenu()
		return nil
	}
	// TUI-side: /h opens the help overlay instead of going to the agent.
	if trimmedText == "/h" {
		m.ta.Reset()
		m.menu.close()
		m.dlg = newHelpDialog()
		m.layout()
		return nil
	}
	// TUI-side: /models opens the model picker instead of going to the agent.
	if trimmedText == "/models" {
		m.ta.Reset()
		m.menu.close()
		m.statusErr = false
		m.status = "loading models…"
		return m.loadModels()
	}
	// TUI-side: /sessions opens the resume picker instead of going to the
	// agent. It only makes sense before a run started, where the picked id
	// replaces the task as what the pending prompt resolves with.
	if trimmedText == "/sessions" {
		m.ta.Reset()
		m.menu.close()
		if m.pending.kind != inTask {
			m.statusErr = true
			m.status = "/sessions is only available before the first task"
			return nil
		}
		m.statusErr = false
		m.working = true
		m.loadingSessions = true
		m.status = "loading sessions…"
		m.layout()
		return m.loadSessions()
	}
	// TUI-side memory commands never reach the agent.
	if cmd, handled := m.memoryCommand(trimmedText); handled {
		m.ta.Reset()
		m.menu.close()
		return cmd
	}
	// TUI-side: a bare mode command at the task prompt switches the agent's
	// mode and keeps the prompt pending instead of starting a run whose first
	// message would be the command itself.
	if m.pending.kind == inTask {
		if mode, ok := agent.ModeCommand(trimmedText); ok {
			m.ta.Reset()
			m.menu.close()
			return m.switchAgentMode(mode)
		}
	}
	// Echo conversation messages into the transcript so the user can see
	// (and select) their own input. Commands in human mode are rendered by
	// the agent; limits are not conversation.
	switch m.pending.kind {
	case inTask, inComment, inReject:
		if t := strings.TrimSpace(text); t != "" {
			m.appendBlock(userBlock{text: t})
		}
		text = m.expandMentions(text)
	}
	m.resolve(inputResult{text: text})
	return nil
}

func (m *model) resolve(res inputResult) {
	if m.pending == nil {
		return
	}
	reply := m.pending.reply
	m.pending = nil
	m.resetPrompt()
	if reply != nil {
		reply <- res
	}
}

func (m *model) resolveReply(reply chan inputResult, res inputResult) {
	m.resetPrompt()
	if reply != nil {
		reply <- res
	}
}

func (m *model) resetPrompt() {
	m.status = ""
	m.statusErr = false
	m.working = false
	m.loadingSessions = false
	m.menu.close()
	m.closeMention()
	m.ta.Reset()
	m.ta.Placeholder = idlePlaceholder
	m.ta.Focus()
	m.dlg = nil
	m.layout()
}

func (m *model) placeholderFor(kind inputKind) string {
	switch kind {
	case inTask:
		return "describe the task…"
	case inCommand:
		return "your command · /h=help"
	case inComment, inReject:
		return "what should the agent do instead? · ctrl-c=abort"
	}
	return ""
}

// selPoint is a position in the transcript: a line index and a display-cell
// column within that line's plain text.
type selPoint struct {
	line int
	col  int
}

// handleMouse implements select-and-copy over the transcript. A press sets
// the anchor, a drag moves the head, and a release copies the exact selected
// text. A click without a drag keeps its old meaning: toggle a tool block.
// Selection works while a modal sheet is up: the sheet renders below the
// viewport, and the row guards here ignore anything outside the transcript,
// matching the wheel's behavior of scrolling the output behind the sheet.
func (m *model) handleMouse(msg tea.MouseMsg) tea.Cmd {
	rows := max(m.headerH, 1) // header may wrap to two rows
	row := msg.Y - rows
	switch {
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft:
		if row < 0 || row >= m.vp.Height {
			return nil
		}
		line := m.vp.YOffset + row
		if line < 0 || line >= len(m.tLines) {
			return nil
		}
		col := m.colAt(line, msg.X)
		m.selecting = true
		m.moved = false
		m.selAnchor, m.selHead = line, line
		m.selAnchorCol, m.selHeadCol = col, col
		if path := os.Getenv("STUBBS_DEBUG_MOUSE"); path != "" {
			debugLine(path, fmt.Sprintf("press accepted: row=%d line=%d col=%d anchor=%d", row, line, col, m.selAnchor))
		}
		m.applySelection()

	case msg.Action == tea.MouseActionMotion && msg.Button == tea.MouseButtonLeft && m.selecting:
		line, col := m.selectionPoint(row, msg.X)
		if line != m.selHead || col != m.selHeadCol {
			m.selHead, m.selHeadCol = line, col
			m.moved = true
			m.applySelection()
		}

	case msg.Action == tea.MouseActionRelease && msg.Button == tea.MouseButtonLeft && m.selecting:
		m.selecting = false
		if path := os.Getenv("STUBBS_DEBUG_MOUSE"); path != "" {
			debugLine(path, fmt.Sprintf("release: anchor=%d head=%d moved=%v", m.selAnchor, m.selHead, m.moved))
		}
		if m.selAnchor < 0 || m.selAnchor >= len(m.tLines) {
			m.clearSelection()
			return nil
		}
		line, col := m.selectionPoint(row, msg.X)
		m.selHead, m.selHeadCol = line, col
		if !m.moved {
			line := m.selAnchor // plain click: keep the old toggle behavior
			m.clearSelection()
			m.toggleBlockAt(line)
			return nil
		}
		text := m.selectedSpanText()
		if strings.TrimSpace(text) == "" {
			m.clearSelection()
			return nil
		}
		m.applySelection()
		return copyCmd(text, strings.Count(text, "\n")+1)
	}
	return nil
}

// selectionPoint maps a viewport row and terminal column to a transcript
// position, clamping drags that leave the viewport to its first/last line.
func (m *model) selectionPoint(row, x int) (line, col int) {
	if len(m.tLines) == 0 {
		return 0, 0
	}
	line = m.vp.YOffset + row
	if row < 0 {
		line = m.vp.YOffset
		x = 0
	} else if row >= m.vp.Height {
		line = m.vp.YOffset + m.vp.Height - 1
		x = m.vp.Width
	}
	line = min(max(line, 0), len(m.tLines)-1)
	return line, m.colAt(line, x)
}

// colAt clamps a terminal column to the display width of a transcript line.
func (m *model) colAt(line, x int) int {
	if line < 0 || line >= len(m.tLines) {
		return 0
	}
	return min(max(x, 0), ansi.StringWidth(m.tLines[line].plain))
}

// orderedSelection returns the anchor/head pair in reading order, clamped to
// the current transcript. ok is false when there is no selection.
func (m *model) orderedSelection() (start, end selPoint, ok bool) {
	if m.selAnchor < 0 || m.selHead < 0 || len(m.tLines) == 0 {
		return selPoint{}, selPoint{}, false
	}
	start = selPoint{line: m.selAnchor, col: m.selAnchorCol}
	end = selPoint{line: m.selHead, col: m.selHeadCol}
	start.line = min(max(start.line, 0), len(m.tLines)-1)
	end.line = min(max(end.line, 0), len(m.tLines)-1)
	start.col = m.colAt(start.line, start.col)
	end.col = m.colAt(end.line, end.col)
	if end.line < start.line || (end.line == start.line && end.col < start.col) {
		start, end = end, start
	}
	return start, end, true
}

// lineSpan returns the selected [lo,hi) cell range on transcript line i.
func (m *model) lineSpan(i int, start, end selPoint) (lo, hi int, ok bool) {
	if i < start.line || i > end.line {
		return 0, 0, false
	}
	lo = 0
	if i == start.line {
		lo = start.col
	}
	hi = ansi.StringWidth(m.tLines[i].plain)
	if i == end.line {
		hi = end.col
	}
	if hi < lo {
		hi = lo
	}
	return lo, hi, true
}

// selectedSpanText joins the exact selected plain-text substrings.
func (m *model) selectedSpanText() string {
	start, end, ok := m.orderedSelection()
	if !ok {
		return ""
	}
	lines := make([]string, 0, end.line-start.line+1)
	for i := start.line; i <= end.line; i++ {
		lo, hi, ok := m.lineSpan(i, start, end)
		if !ok {
			continue
		}
		lines = append(lines, strings.TrimRight(ansi.Cut(m.tLines[i].plain, lo, hi), " "))
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// selRange returns the ordered selection bounds; empty range when inactive.
func (m *model) selRange() (lo, hi int) {
	if m.selAnchor < 0 {
		return 1, 0
	}
	lo, hi = m.selAnchor, m.selHead
	if lo > hi {
		lo, hi = hi, lo
	}
	if hi >= len(m.tLines) {
		hi = len(m.tLines) - 1
	}
	if lo < 0 {
		lo = 0
	}
	return lo, hi
}

// selectedText joins the plain text of the selected lines.
func (m *model) selectedText(lo, hi int) string {
	lines := make([]string, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		lines = append(lines, strings.TrimRight(m.tLines[i].plain, " "))
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func (m *model) clearSelection() {
	m.selAnchor, m.selHead = -1, -1
	m.selAnchorCol, m.selHeadCol = 0, 0
	m.selecting = false
	m.moved = false
	m.applySelection()
}

// copyCmd pushes text to the system clipboard: OSC52 first (works over SSH
// with capable terminals), then the native clipboard.
func copyCmd(text string, lines int) tea.Cmd {
	return func() tea.Msg {
		// OSC52 only helps when the native clipboard is out of reach (SSH).
		// Emitting it locally races the renderer on os.Stdout, so skip it there.
		if len(text) <= 100_000 && (os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "") {
			fmt.Fprint(os.Stdout, osc52.New(text).String())
		}
		_ = clipboard.WriteAll(text)
		return copiedMsg(lines)
	}
}

func pluralLines(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// toggleBlockAt expands/collapses the tool block owning the given
// transcript line index.
func (m *model) toggleBlockAt(row int) {
	if row < 0 {
		return
	}
	for i, end := range m.rows {
		if row < end {
			if tb, ok := m.blocks[i].(toolBlock); ok {
				tb.expanded = !tb.expanded
				m.blocks[i] = tb
				m.dirty = true
			}
			return
		}
	}
}

func (m *model) appendBlock(b block) {
	if m.vp.AtBottom() || m.vp.Height == 0 {
		m.stick = true
	}
	m.blocks = append(m.blocks, b)
	m.dirty = true
}

func (m *model) layout() {
	if m.w == 0 {
		return
	}
	m.ta.SetWidth(max(m.w-2, 1))
	m.headerH = m.headerHeight()
	m.inputH = m.desiredInputH()
	// Budget every transcript-external section so the whole view fits in h
	// rows while keeping at least one transcript row. Trim the optional
	// sections (pending prompt, then status, then the composer) until the view
	// fits; only the status line and composer have a one-row floor.
	statusWant := max(m.statusHeight(), 1)
	pendingWant := m.pendingHeight()
	for i := 0; i < 8; i++ {
		m.statusRows, m.pendingRows = statusWant, pendingWant
		m.ta.SetHeight(m.inputH)
		over := m.usedRows() - (m.h - 1)
		if over <= 0 {
			break
		}
		if pendingWant > 0 {
			d := min(over, pendingWant)
			pendingWant -= d
			over -= d
		}
		if over > 0 && statusWant > 1 {
			d := min(over, statusWant-1)
			statusWant -= d
			over -= d
		}
		if over > 0 && m.inputH > 1 {
			d := min(over, m.inputH-1)
			m.inputH -= d
			over -= d
		}
		if over <= 0 {
			break
		}
	}
	m.statusRows, m.pendingRows = statusWant, pendingWant
	m.ta.SetHeight(m.inputH)
	// Only a change of transcript width needs the (expensive) block re-render;
	// height-only changes just resize the viewport.
	if m.vp.Width != m.w {
		m.dirty = true
	}
	m.vp.Width = m.w
	m.vp.Height = max(m.h-m.usedRows(), 1)
}

// desiredInputH is the composer height needed to show all of its content.
// The textarea word-wraps, so we ask it (via textareaRows) how many display
// rows the value needs instead of estimating; an underestimate makes the
// textarea scroll and hides the first line. The expanded flag (ctrl+e, /m)
// acts as a minimum height, and the result is capped so the transcript
// viewport always keeps at least one row.
func (m *model) desiredInputH() int {
	w := max(m.w-2, 1) // same width layout() gives the textarea
	rows := textareaRows(m.ta.Value(), w)
	if m.expanded {
		rows = max(rows, 8)
	}
	return min(rows, max(m.h-4, 1))
}

// statusHeight is the number of rows statusLine() needs once wrapped.
func (m *model) statusHeight() int {
	text, _ := m.statusContent()
	if text == "" {
		return 0
	}
	return wrapHeight(text, m.w)
}

// pendingHeight is the number of rows the pending prompt title needs. The
// body wraps at w-2 because the "❯ " prefix occupies two columns.
func (m *model) pendingHeight() int {
	if m.pending == nil {
		return 0
	}
	return max(wrapHeight(m.pending.title, max(m.w-2, 1)), 1)
}

// pendingLine renders the pending prompt title, wrapped and with the "❯ "
// marker on the first row. It is clipped to the row budget assigned by
// layout() so it can never push the view off screen.
func (m *model) pendingLine() string {
	if m.pending == nil {
		return ""
	}
	rows := m.pendingRows
	if rows <= 0 {
		rows = m.pendingHeight()
	}
	lines := strings.Split(wrapText(m.pending.title, max(m.w-2, 1)), "\n")
	if len(lines) > rows {
		lines = lines[:rows]
	}
	lines[0] = m.st.agent.Render("❯ ") + m.st.info.Render(lines[0])
	for i := 1; i < len(lines); i++ {
		lines[i] = "  " + m.st.info.Render(lines[i])
	}
	return strings.Join(lines, "\n")
}

// headerHeight is the number of rows the header occupies; it can wrap to two
// rows on narrow terminals once the wordmark and mode badge no longer fit.
func (m *model) headerHeight() int {
	if m.w == 0 {
		return 1
	}
	return max(len(strings.Split(m.header(), "\n")), 1)
}

// usedRows counts every transcript-external row the view needs, using the row
// budgets layout() assigned.
func (m *model) usedRows() int {
	used := max(m.headerH, 1) + max(m.statusRows, 1)
	if m.dlg != nil {
		used += lipgloss.Height(m.dlg.render(m.w, m.st))
	} else {
		used += m.pendingRows
		if mv := m.mentionView(); mv != "" {
			used += lipgloss.Height(mv) + 1 // popup sits above the composer
		}
		used += m.menuHeight()
		used += m.inputH + 2 // composer border
	}
	return used
}

// wrapHeight is the number of display rows text occupies at the given width.
func wrapHeight(text string, width int) int {
	w := max(width, 1)
	if text == "" {
		return 0
	}
	rows := 0
	for _, line := range strings.Split(text, "\n") {
		rows += len(strings.Split(ansi.Wrap(line, w, ""), "\n"))
	}
	return max(rows, 1)
}

// wrapText soft-wraps text to width so it flows onto the next line instead of
// running off the right edge. It wraps on spaces and only breaks mid-word when
// a single token is wider than the available space.
func wrapText(text string, width int) string {
	w := max(width, 1)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if ansi.StringWidth(line) <= w {
			continue
		}
		lines[i] = ansi.Wrap(line, w, "")
	}
	return strings.Join(lines, "\n")
}

func (m *model) renderTranscript() {
	w := max(m.vp.Width, 1)
	rows := make([]int, len(m.blocks))
	lines := make([]tLine, 0, 64)
	total := 0
	for i, b := range m.blocks {
		r := b.render(w, m.st)
		for _, ln := range strings.Split(r, "\n") {
			lines = append(lines, tLine{plain: ansi.Strip(ln), ansi: ln})
		}
		total += strings.Count(r, "\n") + 1
		rows[i] = total
		lines = append(lines, tLine{}) // blank line between blocks
		total++
	}
	m.rows = rows
	m.tLines = lines
	m.dirty = false
	m.applySelection()
	if m.stick {
		m.vp.GotoBottom()
	}
}

// applySelection rebuilds the viewport content from the cached transcript
// lines, highlighting only the selected cell range. Cheap: no block
// re-rendering.
func (m *model) applySelection() {
	if len(m.tLines) == 0 {
		return
	}
	start, end, active := m.orderedSelection()
	parts := make([]string, len(m.tLines))
	for i, l := range m.tLines {
		if !active {
			parts[i] = l.ansi
			continue
		}
		lo, hi, ok := m.lineSpan(i, start, end)
		if !ok {
			parts[i] = l.ansi
			continue
		}
		w := ansi.StringWidth(l.plain)
		if lo == 0 && hi == w {
			txt := l.plain
			if strings.TrimSpace(txt) == "" {
				txt = " "
			}
			parts[i] = m.st.selLine.Render(txt)
			continue
		}
		mid := ansi.Cut(l.plain, lo, hi)
		if mid == "" {
			parts[i] = l.plain
			continue
		}
		parts[i] = ansi.Cut(l.plain, 0, lo) + m.st.selLine.Render(mid) + ansi.Cut(l.plain, hi, w)
	}
	m.vp.SetContent(strings.Join(parts, "\n"))
}

func (m *model) busy() bool {
	return m.working && !m.done && m.pending == nil && m.dlg == nil
}

// statusContent returns the status text (without style) and the style it
// should be rendered in. Keeping the raw text in one place lets statusHeight
// measure exactly what statusLine draws.
func (m *model) statusContent() (string, lipgloss.Style) {
	switch {
	case m.busy():
		return m.sp.View() + " " + m.status, m.st.info
	case m.status == "":
		return "ready", m.st.faint
	case m.done && m.doneOk:
		return "● " + m.status, m.st.ok
	case m.statusErr:
		return "● " + m.status, m.st.errStyle
	default:
		return m.status, m.st.dim
	}
}

// statusLine wraps long statuses (e.g. a long /memory listing) so they stay
// inside the terminal instead of running off the right edge. It is clipped to
// the row budget assigned by layout().
func (m *model) statusLine() string {
	text, style := m.statusContent()
	if text == "" {
		return ""
	}
	rows := m.statusRows
	if rows <= 0 {
		rows = max(m.statusHeight(), 1)
	}
	lines := strings.Split(wrapText(text, m.w), "\n")
	if len(lines) > rows {
		lines = lines[:rows]
	}
	return style.Render(strings.Join(lines, "\n"))
}

func (m *model) header() string {
	left := m.st.title.Render("stubbs") + " " + m.st.modeBadge(m.mode.String())
	right := m.st.faint.Render(m.opts.Model) +
		m.st.dim.Render(fmt.Sprintf(" · step %d · $%.4f", m.steps, m.cost))
	if pad := m.w - plainWidth(left) - plainWidth(right); pad >= 1 {
		return left + strings.Repeat(" ", pad) + right
	}
	return wrapAt(m.w).Render(left)
}

func (m *model) View() string {
	if m.w == 0 {
		return "loading…"
	}
	// Status text and the pending prompt change without going through layout(),
	// so reflow here to keep their row budgets (and the composer/viewport
	// sizes) in step. layout() is cheap unless the width changed.
	m.layout()
	if m.dirty {
		m.renderTranscript()
	}
	var bottom []string
	if m.dlg != nil {
		sheet := lipgloss.PlaceHorizontal(m.w, lipgloss.Center, m.dlg.render(m.w, m.st))
		bottom = append(bottom, sheet)
	} else {
		if m.pending != nil && m.pendingRows > 0 {
			bottom = append(bottom, m.pendingLine())
		}
		if menu := m.renderMenu(); menu != "" {
			bottom = append(bottom, menu)
		}
		if mv := m.mentionView(); mv != "" {
			bottom = append(bottom, lipgloss.PlaceHorizontal(m.w, lipgloss.Center, mv))
		}
		box := m.st.box
		if m.pending != nil || (!m.done && m.status == "") {
			box = m.st.boxFocus
		}
		bottom = append(bottom, box.Render(m.ta.View()))
	}
	return lipgloss.JoinVertical(lipgloss.Left, m.header(), m.vp.View(), m.statusLine(), strings.Join(bottom, "\n"))
}

func fieldInt(fields []string, i int) (int, error) {
	if i >= len(fields) {
		return 0, fmt.Errorf("missing field %d", i)
	}
	return strconv.Atoi(fields[i])
}

func fieldFloat(fields []string, i int) (float64, error) {
	if i >= len(fields) {
		return 0, fmt.Errorf("missing field %d", i)
	}
	return strconv.ParseFloat(fields[i], 32)
}
