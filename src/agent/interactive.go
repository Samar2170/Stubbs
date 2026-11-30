package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"stubbs/src/env"
	"stubbs/src/llm"
	"stubbs/src/prompts"
	"stubbs/src/tools"
	"stubbs/src/types"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrInterrupted           = errors.New("agent: interrupted")
	ErrStepLimitExceeded     = errors.New("agent: step limit exceeded")
	ErrCostLimitExceeded     = errors.New("agent: cost limit exceeded")
	ErrWallTimeLimitExceeded = errors.New("agent: wall time limit exceeded")
	ErrAborted               = errors.New("agent: aborted")
	ErrLimitsExceeded        = errors.New("agent: limits exceeded")
)

type Mode int

const (
	ModeHuman Mode = iota
	ModeConfirm
	ModeYolo
	ModePlan
)

func ParseMode(s string) (Mode, error) {
	switch s {
	case "human":
		return ModeHuman, nil
	case "confirm":
		return ModeConfirm, nil
	case "yolo":
		return ModeYolo, nil
	case "plan":
		return ModePlan, nil
	}
	return ModeConfirm, fmt.Errorf("unknown mode %q (want human, confirm, yolo or plan)", s)
}

func (m Mode) String() string {
	switch m {
	case ModeHuman:
		return "human"
	case ModeConfirm:
		return "confirm"
	case ModeYolo:
		return "yolo"
	case ModePlan:
		return "plan"
	}
	return "confirm"
}

var modeCommands = map[string]Mode{
	"/u": ModeHuman,
	"/c": ModeConfirm,
	"/y": ModeYolo,
	"/p": ModePlan,
}

func modeCommand(s string) (Mode, bool) {
	m, ok := modeCommands[s]
	return m, ok
}

// ModeCommand maps a bare mode slash command ("/u", "/c", "/y", "/p") to its
// mode; ok is false when s is not a mode command.
func ModeCommand(s string) (Mode, bool) {
	return modeCommand(s)
}

type UI interface {
	Info(format string, args ...any)
	Assistant(step int, cost float32, msg types.Message)
	Observation(call types.ToolCall, out types.ExecutionOutput)
	Status(text string)
	ModeChanged(m Mode)
	ModelChanged(model string)
	AskConfirm(commands []string) (string, error)
	AskCommand() (string, error)
	AskComment() (string, error)
	AskExit() (string, error)
	AskPlan(plan string) (string, error)
	AskNewLimits(curSteps, stepLimit int, curCost, costLimit float32) (steps int, cost float32, ok bool, err error)
}

type InteractiveConfig struct {
	AgentConfig
	Mode             Mode
	WhitelistActions []string // regexes; matching commands skip confirmation
	ConfirmExit      bool
	AutoQuit         bool
	// BashConfined reports that bash runs sandboxed (writes confined to the
	// working directory, network unshared), so its commands skip confirmation.
	BashConfined bool
	// BashTool, when set, lets plan mode toggle the tool's read-only sandbox.
	// Optional: without it plan mode relies on the command interceptor alone.
	BashTool *tools.BashTool
	// Workdir is the root against which @file mentions in prompts are
	// resolved. Empty disables mention expansion.
	Workdir string
}

type InteractiveAgent struct {
	*Agent
	cfg         InteractiveConfig
	ui          UI
	whitelist   []*regexp.Regexp
	interrupted atomic.Bool
	stepMu      sync.Mutex
	stepCancel  context.CancelFunc
}

func NewInteractiveAgent(cfg InteractiveConfig, client llm.ModelClient, environ env.Environment, model string, ui UI) (*InteractiveAgent, error) {
	return newInteractiveAgent(cfg, client, environ, model, ui, nil)
}

// NewInteractiveAgentOnSession builds an interactive agent that continues a
// stored transcript instead of opening a fresh one. The conversation is
// replayed by the UI; Run starts without appending a task.
func NewInteractiveAgentOnSession(cfg InteractiveConfig, client llm.ModelClient, environ env.Environment, model string, ui UI, sessionID uint) (*InteractiveAgent, error) {
	s, err := resumeSession(sessionID, model)
	if err != nil {
		return nil, err
	}
	ia, err := newInteractiveAgent(cfg, client, environ, model, ui, s)
	if err != nil {
		s.Close()
		return nil, err
	}
	return ia, nil
}

func newInteractiveAgent(cfg InteractiveConfig, client llm.ModelClient, environ env.Environment, model string, ui UI, s *Session) (*InteractiveAgent, error) {
	if ui == nil {
		return nil, fmt.Errorf("agent: interactive agent requires a UI")
	}
	base, err := NewAgentWithSession(&cfg.AgentConfig, client, environ, model, false, s)
	if err != nil {
		return nil, err
	}
	ia := &InteractiveAgent{Agent: base, cfg: cfg, ui: ui}
	for _, pattern := range cfg.WhitelistActions {
		re, err := regexp.Compile(pattern)
		if err != nil {
			base.Close()
			return nil, fmt.Errorf("whitelist %q: %w", pattern, err)
		}
		ia.whitelist = append(ia.whitelist, re)
	}
	ia.applyModeEffects(cfg.Mode)
	return ia, nil
}

func (ia *InteractiveAgent) Mode() Mode { return ia.cfg.Mode }

// applyMode switches the interaction mode: it swaps the system prompt,
// installs or clears the plan-mode execution guard, and reports the change.
func (ia *InteractiveAgent) applyMode(m Mode) {
	if ia.cfg.Mode == m {
		ia.ui.Info("Already in %s mode.", m)
		return
	}
	ia.cfg.Mode = m
	ia.applyModeEffects(m)
	ia.ui.ModeChanged(m)
	ia.ui.Info("Switched to %s mode.", m)
}

// applyModeEffects installs the prompt and execution guard for m without
// notifying the UI; it is idempotent and safe at construction time.
func (ia *InteractiveAgent) applyModeEffects(m Mode) {
	switch m {
	case ModePlan:
		ia.Agent.setSystemPrompt(prompts.PlanMode)
		ia.Agent.Interceptor = planModeInterceptor
	default:
		ia.Agent.setSystemPrompt(SYSTEM_TEMPLATE)
		ia.Agent.Interceptor = nil
	}
	if ia.cfg.BashTool != nil {
		ia.cfg.BashTool.ReadOnly = m == ModePlan
	}
}

// SetMode switches the interaction mode from outside the run loop, e.g.
// when the user types a mode command at the task prompt before Run starts.
func (ia *InteractiveAgent) SetMode(m Mode) { ia.applyMode(m) }

// SetModel switches the active model and reports the change to the UI.
func (ia *InteractiveAgent) SetModel(model string) {
	if model == "" {
		return
	}
	if ia.Agent.Model == model {
		ia.ui.Info("Already using %s.", model)
		return
	}
	ia.Agent.SetModel(model)
	ia.ui.ModelChanged(model)
	ia.ui.Info("Switched to model %s.", model)
}

// Run records the task and starts (or continues) the agent loop.
func (ia *InteractiveAgent) Run(ctx context.Context, task string) (string, error) {
	defer ia.Close()
	if err := ia.Agent.appendMessage(types.Message{Role: types.RoleUser, Content: ia.expandMentions(task)}); err != nil {
		return "", err
	}
	return ia.runLoop(ctx)
}

// Resume continues a loaded session without appending a task: the history
// ends where the previous run left off.
func (ia *InteractiveAgent) Resume(ctx context.Context) (string, error) {
	defer ia.Close()
	return ia.runLoop(ctx)
}

func (ia *InteractiveAgent) runLoop(ctx context.Context) (string, error) {
	a := ia.Agent
	if a.config.WallTimeLimit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second*time.Duration(a.config.WallTimeLimit))
		defer cancel()
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := ia.checkBudget(); err != nil {
			return "", err
		}
		if ia.cfg.Mode == ModeHuman {
			cmd, ok, err := ia.humanCommand()
			if err != nil {
				cont, err := ia.promptErr(err)
				if err != nil {
					return "", err
				}
				if cont {
					continue
				}
				return "", nil
			}
			if ok {
				if err := ia.userExecute(ctx, cmd); err != nil {
					return "", err
				}
				if err := ia.maybeComment(); err != nil {
					return "", err
				}
				continue
			}
		}
		msg, err := ia.modelStep(ctx)
		if err != nil {
			if ia.takeInterrupt() {
				if cerr := ia.interruptComment(); cerr != nil {
					return "", cerr
				}
				continue
			}
			return "", err
		}
		ia.ui.Assistant(a.Steps, a.Cost, msg)
		if len(msg.ToolCalls) == 0 {
			done, err := ia.finish(msg.Content)
			if err != nil {
				cont, rerr := ia.promptErr(err)
				if rerr != nil {
					return "", rerr
				}
				if cont {
					continue
				}
				return "", err
			}
			if done {
				return msg.Content, nil
			}
			continue
		}
		approved, err := ia.confirmCalls(msg.ToolCalls)
		if err != nil {
			// TODO: this block is repeated way too much
			cont, rerr := ia.promptErr(err)
			if rerr != nil {
				return "", rerr
			}
			if cont {
				continue
			}
			return "", err
		}
		if !approved {
			continue
		}
		ia.ui.Status(fmt.Sprintf("running %s...", plural(len(msg.ToolCalls), "command")))
		// Register a cancel for tool execution too, so ESC/ctrl-c can stop a
		// long-running command instead of leaving the UI apparently frozen.
		runCtx, cancelRuns := context.WithCancel(ctx)
		ia.setStepCancel(cancelRuns)
		outputs, err := a.executeRuns(runCtx, msg.ToolCalls)
		ia.setStepCancel(nil)
		cancelRuns()
		if err != nil {
			return "", err
		}
		for i, call := range msg.ToolCalls {
			ia.ui.Observation(call, outputs[i])
		}
		if err := ia.maybeComment(); err != nil {
			return "", err
		}
	}

}

func (ia *InteractiveAgent) modelStep(ctx context.Context) (types.Message, error) {
	for {
		ia.ui.Status("waiting for LLM...")
		sctx, cancel := context.WithCancel(ctx)
		ia.setStepCancel(cancel)
		msg, err := ia.Agent.respond(sctx)
		cancel()
		ia.setStepCancel(nil)
		if err == nil {
			return msg, nil
		}
		if ctx.Err() != nil {
			return types.Message{}, ctx.Err()
		}
		if ia.takeInterrupt() {
			if cerr := ia.interruptComment(); cerr != nil {
				return types.Message{}, cerr
			}
			continue
		}
		return types.Message{}, err
	}
}

// WHY WOULD A USER ISSUE A COMMAND HIMSELF?
// userExecute runs a user-issued command in human mode. The command is
// recorded as an assistant tool call so the observation has a matching
// tool_call_id in the API history.
func (ia *InteractiveAgent) userExecute(ctx context.Context, cmd string) error {
	a := ia.Agent
	call := types.ToolCall{
		ID:       fmt.Sprintf("user-%d", a.ModelCalls+1),
		Type:     "function",
		Function: types.FunctionCall{Name: "bash", Arguments: marshalCommand(cmd)},
	}
	assistant := types.Message{
		Role:      types.RoleAssistant,
		Content:   fmt.Sprintf("User command:\n```bash\n%s\n```", cmd),
		ToolCalls: []types.ToolCall{call},
	}
	if err := a.appendMessage(assistant); err != nil {
		return err
	}
	ia.ui.Assistant(a.Steps, a.Cost, assistant)
	ia.ui.Status("running your command...")
	out := a.Environment.Execute(ctx, call)
	ia.ui.Observation(call, out)
	return a.appendMessage(types.Message{
		Role:       types.RoleTool,
		Content:    renderExecution(out),
		ToolCallID: call.ID,
		Name:       call.Function.Name,
	})
}

func marshalCommand(cmd string) string {
	b, err := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: cmd})
	if err != nil {
		return `{"command": ""}`
	}
	return string(b)
}

func (ia *InteractiveAgent) checkBudget() error {
	if ia.cfg.StepLimit <= 0 && ia.cfg.CostLimit <= 0 {
		return nil
	}
	for ia.exceeded() {
		if ia.cfg.AutoQuit {
			return ErrLimitsExceeded
		}
		ia.ui.Info("Limits exceeded. Limits: %d steps, $%.2f. Current spend: %d steps, $%.4f.",
			ia.cfg.StepLimit, ia.cfg.CostLimit, ia.Steps, ia.Cost)
		steps, cost, ok, err := ia.ui.AskNewLimits(ia.Steps, ia.cfg.StepLimit, ia.Cost, ia.cfg.CostLimit)
		if err != nil {
			return err
		}
		if !ok {
			return ErrLimitsExceeded
		}
		if steps > 0 {
			ia.cfg.StepLimit = steps
		}
		if cost > 0 {
			ia.cfg.CostLimit = cost
		}
	}
	return nil
}

func (ia *InteractiveAgent) exceeded() bool {
	if ia.cfg.StepLimit > 0 && ia.Steps >= ia.cfg.StepLimit {
		return true
	}
	return ia.cfg.CostLimit > 0 && ia.Cost > ia.cfg.CostLimit
}

func (ia *InteractiveAgent) humanCommand() (cmd string, ok bool, err error) {
	for {
		ia.ui.Status("human mode — type the next command")
		input, err := ia.ui.AskCommand()
		if err != nil {
			return "", false, err
		}
		input = strings.TrimSpace(input)
		switch {
		case input == "":
			continue
		case input == "/h":
			ia.printHelp()
		case input == "/m":
			ia.ui.Info("Input is multiline already; use ctrl+e to expand it.")
		case input == "/u":
			ia.applyMode(ModeHuman) // prints "Already in human mode."
		default:
			if m, isMode := modeCommand(input); isMode {
				ia.applyMode(m)
				return "", false, nil // switching mode hands control back to the model
			}
			if strings.HasPrefix(input, "/") {
				ia.printHelp()
				continue
			}
			return input, true, nil
		}
	}
}

// Interrupt is called by the UI when the user pressed Ctrl-C while the agent
// was busy. It cancels the in-flight model call or tool execution; the agent
// then asks for a comment instead of aborting.
func (ia *InteractiveAgent) Interrupt() {
	ia.interrupted.Store(true)
	ia.stepMu.Lock()
	cancel := ia.stepCancel
	ia.stepMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// setStepCancel records the cancel func of the operation currently in flight
// (a model call or a batch of tool executions) so Interrupt can cancel it.
func (ia *InteractiveAgent) setStepCancel(cancel context.CancelFunc) {
	ia.stepMu.Lock()
	ia.stepCancel = cancel
	ia.stepMu.Unlock()
}

func (ia *InteractiveAgent) takeInterrupt() bool {
	return ia.interrupted.CompareAndSwap(true, false)
}

func (ia *InteractiveAgent) promptErr(err error) (bool, error) {
	if errors.Is(err, ErrInterrupted) {
		if cerr := ia.interruptComment(); cerr != nil {
			return false, cerr
		}
		return true, nil
	}
	return false, err
}

func (ia *InteractiveAgent) maybeComment() error {
	if !ia.takeInterrupt() {
		return nil
	}
	return ia.interruptComment()
}

func (ia *InteractiveAgent) interruptComment() error {
	for {
		text, err := ia.ui.AskComment()
		if err != nil {
			return err //ErrAborted: user pressed Ctrl+C
		}
		text = strings.TrimSpace(text)
		switch {
		case text == "/h":
			ia.printHelp()
			continue
		case text == "/m":
			ia.ui.Info("Input is multiline already; use ctrl+e to expand it.")
			continue
		}
		if m, isMode := modeCommand(text); isMode {
			ia.applyMode(m)
			text = "Temporary interruption caught."
		}
		return ia.appendMessage(types.Message{
			Role:    types.RoleUser,
			Content: fmt.Sprintf("Interrupted by user: %s", ia.expandMentions(text)),
		})
	}
}

func (ia *InteractiveAgent) confirmCalls(calls []types.ToolCall) (bool, error) {
	if ia.cfg.Mode != ModeConfirm {
		return true, nil
	}
	commands := make([]string, 0, len(calls))
	needsConfirm := false
	for _, call := range calls {
		cmd := CommandOf(call)
		commands = append(commands, cmd)
		if !ia.whitelisted(cmd) && !ia.autoApproved(call) {
			needsConfirm = true
		}
	}
	if !needsConfirm {
		return true, nil
	}
	for {
		ia.ui.Status("confirm action")
		text, err := ia.ui.AskConfirm(commands)
		if err != nil {
			return false, err
		}
		text = strings.TrimSpace(text)
		switch {
		case text == "":
			return true, nil
		case text == "/y":
			ia.applyMode(ModeYolo)
			return true, nil
		case text == "/c":
			ia.applyMode(ModeConfirm) // prints "Already in confirm mode."
		case text == "/p":
			ia.applyMode(ModePlan)
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: "Commands not executed. Switching to plan mode.",
			}); err != nil {
				return false, err
			}
			return false, nil
		case text == "/h":
			ia.printHelp()
		case text == "/m":
			ia.ui.Info("Input is multiline already; use ctrl+e to expand it.")
		case text == "/u":
			ia.applyMode(ModeHuman)
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: "Commands not executed. Switching to human mode",
			}); err != nil {
				return false, err
			}
			return false, nil
		case strings.HasPrefix(text, "/"):
			ia.printHelp()
		default:
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: fmt.Sprintf("Commands not executed. The user rejected your commands with the following message: %s", ia.expandMentions(text)),
			}); err != nil {
				return false, err
			}
			return false, nil
		}
	}
}

func (ia *InteractiveAgent) whitelisted(cmd string) bool {
	for _, re := range ia.whitelist {
		if re.MatchString(cmd) {
			return true
		}
	}
	return false
}

// autoApproved reports whether a call can run without confirmation because it
// is guaranteed to stay inside the working directory. Bash qualifies only when
// it actually runs sandboxed.
func (ia *InteractiveAgent) autoApproved(call types.ToolCall) bool {
	return call.Function.Name == "bash" && ia.cfg.BashConfined
}

// CommandOf extracts the human-readable command from a tool call.
func CommandOf(call types.ToolCall) string {
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err == nil && args.Command != "" {
		return args.Command
	}
	return call.Function.Arguments
}

func (ia *InteractiveAgent) finish(content string) (bool, error) {
	if ia.cfg.Mode == ModePlan {
		return ia.finishPlan(content)
	}
	if !ia.cfg.ConfirmExit {
		return true, nil
	}
	for {
		ia.ui.Status("agent wants to finish")
		text, err := ia.ui.AskExit()
		if err != nil {
			return false, err
		}
		text = strings.TrimSpace(text)
		switch {
		case text == "":
			return true, nil
		case text == "/h":
			ia.printHelp()
		case text == "/m":
			ia.ui.Info("Input is multiline already; use ctrl+e to expand it.")
		case text == "/p":
			ia.applyMode(ModePlan)
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: "The user asked to switch to plan mode.",
			}); err != nil {
				return false, err
			}
			return false, nil
		case text == "/u":
			ia.applyMode(ModeHuman)
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: "Switched to human mode.",
			}); err != nil {
				return false, err
			}
			return false, nil
		default:
			if m, isMode := modeCommand(text); isMode {
				ia.applyMode(m) // /y, /c: switch and ask again
				continue
			}
			if strings.HasPrefix(text, "/") {
				ia.printHelp()
				continue
			}
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: fmt.Sprintf("The user added a new task: %s", ia.expandMentions(text)),
			}); err != nil {
				return false, err
			}
			return false, nil
		}
	}
}

// finishPlan handles the end of a plan-mode reply. The user approves the plan
// ("" in confirm mode, "/y" in yolo mode), sends free-text feedback to keep
// planning, or switches modes. It never finishes the run; approval hands
// execution back to the model in the chosen mode.
func (ia *InteractiveAgent) finishPlan(plan string) (bool, error) {
	for {
		ia.ui.Status("review plan")
		text, err := ia.ui.AskPlan(plan)
		if err != nil {
			return false, err
		}
		text = strings.TrimSpace(text)
		switch {
		case text == "":
			return false, ia.approvePlan(ModeConfirm)
		case text == "/y":
			return false, ia.approvePlan(ModeYolo)
		case text == "/c":
			ia.applyMode(ModeConfirm) // switch, then ask again
		case text == "/p":
			ia.ui.Info("Already in plan mode.")
		case text == "/h":
			ia.printHelp()
		case text == "/m":
			ia.ui.Info("Input is multiline already; use ctrl+e to expand it.")
		case text == "/u":
			ia.applyMode(ModeHuman)
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: "Switched to human mode.",
			}); err != nil {
				return false, err
			}
			return false, nil
		case strings.HasPrefix(text, "/"):
			ia.printHelp()
		default:
			if err := ia.appendMessage(types.Message{
				Role:    types.RoleUser,
				Content: fmt.Sprintf("The user reviewed the plan with this feedback: %s", ia.expandMentions(text)),
			}); err != nil {
				return false, err
			}
			return false, nil
		}
	}
}

// approvePlan records plan approval and hands execution back to the model in
// the requested mode.
func (ia *InteractiveAgent) approvePlan(m Mode) error {
	ia.applyMode(m)
	return ia.appendMessage(types.Message{
		Role:    types.RoleUser,
		Content: "The user approved the plan. Implement it now.",
	})
}

func (ia *InteractiveAgent) printHelp() {
	ia.ui.Info("Current mode: %s", ia.cfg.Mode)
	ia.ui.Info("/y — switch to yolo mode (execute LM commands without confirmation)")
	ia.ui.Info("/c — switch to confirm mode (ask before executing LM commands)")
	ia.ui.Info("/u — switch to human mode (execute commands issued by the user)")
	ia.ui.Info("/p — switch to plan mode (read-only exploration; the agent proposes a plan)")
	ia.ui.Info("/models — browse and switch the active model")
	ia.ui.Info("/sessions — resume a previous session (before the first task)")
	ia.ui.Info("/m — expand the input box (multiline editing)")
	ia.ui.Info("@file — attach a file's contents to your prompt")
	ia.ui.Info("/h — show this help")
}

// expandMentions resolves @file references in user prompts into attached file
// contents, so the model receives the context without spending a tool call.
func (ia *InteractiveAgent) expandMentions(text string) string {
	return ExpandFileMentions(text, ia.cfg.Workdir)
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}
