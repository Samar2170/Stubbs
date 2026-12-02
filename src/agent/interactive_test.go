package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stubbs/src/config"
	"stubbs/src/llm"
	"stubbs/src/prompts"
	"stubbs/src/types"
)

type stubUI struct {
	askNewLimits func(curSteps, stepLimit int, curCost, costLimit float32) (steps int, cost float32, ok bool, err error)
	askConfirm   func(commands []string) (string, error)
	askPlan      func(plan string) (string, error)
	infoN        int
}

func (s *stubUI) Info(format string, args ...any) { s.infoN++ }
func (s *stubUI) Assistant(step int, cost float32, msg types.Message) {}
func (s *stubUI) Observation(call types.ToolCall, out types.ExecutionOutput) {
}
func (s *stubUI) Status(text string)        {}
func (s *stubUI) ModeChanged(m Mode)        {}
func (s *stubUI) ModelChanged(model string) {}
func (s *stubUI) AskConfirm(commands []string) (string, error) {
	if s.askConfirm != nil {
		return s.askConfirm(commands)
	}
	return "", nil
}
func (s *stubUI) AskCommand() (string, error) { return "", nil }
func (s *stubUI) AskComment() (string, error) { return "", nil }
func (s *stubUI) AskExit() (string, error)    { return "", nil }
func (s *stubUI) AskPlan(plan string) (string, error) {
	if s.askPlan != nil {
		return s.askPlan(plan)
	}
	return "", nil
}
func (s *stubUI) AskNewLimits(curSteps, stepLimit int, curCost, costLimit float32) (int, float32, bool, error) {
	if s.askNewLimits != nil {
		return s.askNewLimits(curSteps, stepLimit, curCost, costLimit)
	}
	return 0, 0, false, nil
}

func TestConfirmCallsSkipsSandboxedBash(t *testing.T) {
	asked := false
	ui := &stubUI{askConfirm: func([]string) (string, error) {
		asked = true
		return "", nil
	}}
	ia := &InteractiveAgent{cfg: InteractiveConfig{Mode: ModeConfirm, BashConfined: true}, ui: ui}
	calls := []types.ToolCall{{Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}}

	ok, err := ia.confirmCalls(calls)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("sandboxed bash should be approved")
	}
	if asked {
		t.Fatal("sandboxed bash should not prompt for confirmation")
	}
}

func TestConfirmCallsPromptsWhenUnconfined(t *testing.T) {
	asked := false
	ui := &stubUI{askConfirm: func([]string) (string, error) {
		asked = true
		return "", nil
	}}
	ia := &InteractiveAgent{cfg: InteractiveConfig{Mode: ModeConfirm, BashConfined: false}, ui: ui}
	calls := []types.ToolCall{{Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}}

	ok, err := ia.confirmCalls(calls)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("empty confirmation should approve")
	}
	if !asked {
		t.Fatal("unconfined bash should prompt for confirmation")
	}
}

func TestCheckBudgetAutoQuitSkipsPrompt(t *testing.T) {
	cfg := InteractiveConfig{AgentConfig: AgentConfig{StepLimit: 1, CostLimit: 1}, AutoQuit: true}
	ia := &InteractiveAgent{cfg: cfg, ui: &stubUI{}}
	ia.Agent = &Agent{config: &ia.cfg.AgentConfig, Steps: 1, Cost: 2}
	if err := ia.checkBudget(); !errors.Is(err, ErrLimitsExceeded) {
		t.Fatalf("want ErrLimitsExceeded, got %v", err)
	}
}

func TestCommandOf(t *testing.T) {
	cases := []struct {
		name string
		call types.ToolCall
		want string
	}{
		{
			name: "bash command",
			call: types.ToolCall{Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls -la"}`}},
			want: "ls -la",
		},
		{
			name: "unknown falls back to raw",
			call: types.ToolCall{Function: types.FunctionCall{Name: "mystery", Arguments: `{"x":1}`}},
			want: `{"x":1}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CommandOf(tc.call); got != tc.want {
				t.Fatalf("CommandOf = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckBudgetPromptsForLimits(t *testing.T) {
	asked := false
	ui := &stubUI{
		askNewLimits: func(curSteps, stepLimit int, curCost, costLimit float32) (int, float32, bool, error) {
			asked = true
			return stepLimit * 10, costLimit * 10, true, nil
		},
	}
	cfg := InteractiveConfig{AgentConfig: AgentConfig{StepLimit: 1, CostLimit: 1}}
	ia := &InteractiveAgent{cfg: cfg, ui: ui}
	ia.Agent = &Agent{config: &ia.cfg.AgentConfig, Steps: 1, Cost: 2}
	if err := ia.checkBudget(); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if !asked {
		t.Fatal("expected AskNewLimits to be called")
	}
}

// planTestAgent builds an InteractiveAgent in the given mode with a fresh
// history and no session, so appendMessage only touches Messages. It applies
// the mode effects just like NewInteractiveAgent does.
func planTestAgent(t *testing.T, mode Mode, ui UI) *InteractiveAgent {
	t.Helper()
	ia := &InteractiveAgent{cfg: InteractiveConfig{Mode: mode}, ui: ui}
	ia.Agent = &Agent{config: &ia.cfg.AgentConfig, Messages: []types.Message{{Role: types.RoleSystem, Content: SYSTEM_TEMPLATE}}}
	ia.applyModeEffects(mode)
	return ia
}

func lastUserMessage(a *Agent) string {
	for i := len(a.Messages) - 1; i >= 0; i-- {
		if a.Messages[i].Role == types.RoleUser {
			return a.Messages[i].Content
		}
	}
	return ""
}

func TestApplyModeSwapsPromptAndGuard(t *testing.T) {
	ia := planTestAgent(t, ModeConfirm, &stubUI{})

	ia.applyMode(ModePlan)
	if got := ia.Agent.Messages[0].Content; got != prompts.PlanMode {
		t.Fatalf("plan prompt not installed: %q", got[:40])
	}
	if ia.Agent.Interceptor == nil {
		t.Fatal("plan mode should install an interceptor")
	}
	if ia.cfg.Mode != ModePlan {
		t.Fatalf("mode = %v, want plan", ia.cfg.Mode)
	}

	ia.applyMode(ModeConfirm)
	if got := ia.Agent.Messages[0].Content; got != SYSTEM_TEMPLATE {
		t.Fatalf("base prompt not restored: %q", got)
	}
	if ia.Agent.Interceptor != nil {
		t.Fatal("leaving plan mode should clear the interceptor")
	}
}

func TestApplyModeSameModeInforms(t *testing.T) {
	ui := &stubUI{}
	ia := planTestAgent(t, ModePlan, ui)

	ia.applyMode(ModePlan)
	if ia.cfg.Mode != ModePlan || ui.infoN == 0 {
		t.Fatalf("redundant switch should inform without changing mode (infos=%d)", ui.infoN)
	}
	if ia.Agent.Messages[0].Content != prompts.PlanMode {
		t.Fatal("redundant switch must not disturb the plan prompt")
	}
}

func TestNewAgentAppliesPlanModeEffects(t *testing.T) {
	ia := planTestAgent(t, ModePlan, &stubUI{})
	if ia.Agent.Messages[0].Content != prompts.PlanMode {
		t.Fatal("plan prompt should be applied at construction")
	}
	if ia.Agent.Interceptor == nil {
		t.Fatal("interceptor should be applied at construction")
	}
}

func TestFinishPlanApproveSwitchesToConfirm(t *testing.T) {
	asked := false
	ui := &stubUI{askPlan: func(string) (string, error) {
		asked = true
		return "", nil
	}}
	ia := planTestAgent(t, ModePlan, ui)

	done, err := ia.finishPlan("the plan")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if done {
		t.Fatal("approval should hand control back to the model, not finish")
	}
	if !asked {
		t.Fatal("expected AskPlan to be called")
	}
	if ia.cfg.Mode != ModeConfirm {
		t.Fatalf("mode = %v, want confirm", ia.cfg.Mode)
	}
	if got := lastUserMessage(ia.Agent); !strings.Contains(got, "approved the plan") {
		t.Fatalf("approval message missing, got %q", got)
	}
}

func TestFinishPlanApproveAsYolo(t *testing.T) {
	ui := &stubUI{askPlan: func(string) (string, error) { return "/y", nil }}
	ia := planTestAgent(t, ModePlan, ui)

	done, err := ia.finishPlan("the plan")
	if err != nil || done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if ia.cfg.Mode != ModeYolo {
		t.Fatalf("mode = %v, want yolo", ia.cfg.Mode)
	}
	if got := lastUserMessage(ia.Agent); !strings.Contains(got, "approved the plan") {
		t.Fatalf("approval message missing, got %q", got)
	}
}

func TestFinishPlanFeedbackKeepsPlanning(t *testing.T) {
	ui := &stubUI{askPlan: func(string) (string, error) { return "also cover the sandbox tests", nil }}
	ia := planTestAgent(t, ModePlan, ui)

	done, err := ia.finishPlan("the plan")
	if err != nil || done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if ia.cfg.Mode != ModePlan {
		t.Fatalf("mode = %v, want still plan", ia.cfg.Mode)
	}
	if got := lastUserMessage(ia.Agent); !strings.Contains(got, "also cover the sandbox tests") {
		t.Fatalf("feedback message missing, got %q", got)
	}
}

func TestFinishPlanSwitchToHuman(t *testing.T) {
	ui := &stubUI{askPlan: func(string) (string, error) { return "/u", nil }}
	ia := planTestAgent(t, ModePlan, ui)

	done, err := ia.finishPlan("the plan")
	if err != nil || done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if ia.cfg.Mode != ModeHuman {
		t.Fatalf("mode = %v, want human", ia.cfg.Mode)
	}
	if got := lastUserMessage(ia.Agent); !strings.Contains(got, "Switched to human mode") {
		t.Fatalf("human-mode message missing, got %q", got)
	}
}

func TestFinishDispatchesToPlan(t *testing.T) {
	asked := false
	ui := &stubUI{askPlan: func(string) (string, error) {
		asked = true
		return "", nil
	}}
	ia := planTestAgent(t, ModePlan, ui)

	done, err := ia.finish("the plan")
	if err != nil || done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if !asked {
		t.Fatal("finish in plan mode should ask for plan review")
	}
}

// stubEnv counts executions so tests can prove a call never ran.
type stubEnv struct {
	calls int
}

func (s *stubEnv) Execute(ctx context.Context, call types.ToolCall) types.ExecutionOutput {
	s.calls++
	return types.ExecutionOutput{Output: "ran"}
}

func TestExecuteRunsInterceptorGatesExecution(t *testing.T) {
	blocked := 0
	env := &stubEnv{}
	a := &Agent{
		config:      &AgentConfig{},
		Environment: env,
		Messages:    []types.Message{{Role: types.RoleSystem, Content: SYSTEM_TEMPLATE}},
		Interceptor: func(call types.ToolCall) (types.ExecutionOutput, bool) {
			if strings.Contains(call.Function.Arguments, "rm") {
				blocked++
				return types.ExecutionOutput{Error: "plan mode: blocked", Code: -1}, true
			}
			return types.ExecutionOutput{}, false
		},
	}
	calls := []types.ToolCall{
		{ID: "1", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}},
		{ID: "2", Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"rm -rf /"}`}},
	}
	outputs, err := a.executeRuns(context.Background(), calls)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if env.calls != 1 {
		t.Fatalf("environment executed %d calls, want 1 (the blocked one must not run)", env.calls)
	}
	if blocked != 1 {
		t.Fatalf("interceptor blocked %d calls, want 1", blocked)
	}
	if outputs[0].Output != "ran" {
		t.Fatalf("allowed call output = %q", outputs[0].Output)
	}
	if outputs[1].Error == "" || outputs[1].Code != -1 {
		t.Fatalf("blocked call should record the synthetic error, got %+v", outputs[1])
	}
	if len(a.Messages) != 3 { // system + 2 tool results
		t.Fatalf("tool results not appended: %d messages", len(a.Messages))
	}
}

func TestConfirmCallsPlanSwitchRejectsCommands(t *testing.T) {
	ui := &stubUI{askConfirm: func([]string) (string, error) { return "/p", nil }}
	ia := planTestAgent(t, ModeConfirm, ui)

	calls := []types.ToolCall{{Function: types.FunctionCall{Name: "bash", Arguments: `{"command":"make install"}`}}}
	ok, err := ia.confirmCalls(calls)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("/p must reject the pending commands")
	}
	if ia.cfg.Mode != ModePlan {
		t.Fatalf("mode = %v, want plan", ia.cfg.Mode)
	}
	if got := lastUserMessage(ia.Agent); !strings.Contains(got, "Switching to plan mode") {
		t.Fatalf("plan-switch message missing, got %q", got)
	}
}

type stubModel struct {
	calls int
	reply types.Message
}

func (s *stubModel) CompleteText(ctx context.Context, messages []types.Message) (llm.ORChatResponse, error) {
	s.calls++
	return llm.ORChatResponse{
		Choices: []llm.Choice{{Message: llm.ResponseMessage{
			Role:    types.RoleAssistant,
			Content: s.reply.Content,
		}}},
	}, nil
}

func TestResumeContinuesLoadedSession(t *testing.T) {
	dir := t.TempDir()
	old := config.SessionsDir
	config.SessionsDir = dir
	t.Cleanup(func() { config.SessionsDir = old })
	writeSessionFile(t, dir, "session_77.jsonl", []sessionRecord{
		{Type: types.RoleUser, Content: "half-done task", Model: "m/1"},
		{Type: types.RoleAssistant, Content: "progress so far", Model: "m/1"},
	})

	client := &stubModel{reply: types.Message{Content: "picked up where we left off"}}
	ia, err := NewInteractiveAgentOnSession(InteractiveConfig{Mode: ModeConfirm}, client, &stubEnv{}, "m/1", &stubUI{}, 77)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ia.Resume(context.Background())
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if out != "picked up where we left off" {
		t.Errorf("Resume = %q", out)
	}
	if client.calls != 1 {
		t.Errorf("model called %d times, want 1", client.calls)
	}
	hist := ia.Session.History()
	if len(hist) != 4 { // system + 2 loaded + the new assistant reply
		t.Fatalf("history has %d messages: %+v", len(hist), hist)
	}
	if hist[1].Content != "half-done task" || hist[2].Content != "progress so far" {
		t.Errorf("loaded history not in order: %+v", hist)
	}
	// Resume must not append a user task before the first model call.
	if hist[3].Role != types.RoleAssistant {
		t.Errorf("Resume appended %q before the model reply", hist[3].Role)
	}
}

func TestNewInteractiveAgentOnSessionEmptyFails(t *testing.T) {
	dir := t.TempDir()
	old := config.SessionsDir
	config.SessionsDir = dir
	t.Cleanup(func() { config.SessionsDir = old })
	if err := os.WriteFile(filepath.Join(dir, "session_1.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewInteractiveAgentOnSession(InteractiveConfig{}, &stubModel{}, &stubEnv{}, "m", &stubUI{}, 1); err == nil {
		t.Fatal("expected an error for an empty session file")
	}
}
