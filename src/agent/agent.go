package agent

import (
	"context"
	"fmt"
	"strings"
	agentcontext "stubbs/src/agent/context"
	"stubbs/src/env"
	"stubbs/src/llm"
	"stubbs/src/types"
	"time"
)

var SYSTEM_TEMPLATE = "You are a helpful assistant that can interact with a computer."

const modelTokenLimit = 1_000_000

type AgentConfig struct {
	StepLimit     int
	CostLimit     float32
	WallTimeLimit int
}

type Agent struct {
	config      *AgentConfig
	Model       string
	Tools       []types.Tool
	ModelClient llm.ModelClient
	StartTime   time.Time
	Cost        float32
	Steps       int
	ModelCalls  int
	Messages    []types.Message
	Environment env.Environment
	Session     *Session
	Context     *agentcontext.Context
	// Interceptor, when set, is consulted before each tool call in
	// executeRuns. It returns (output, true) to record a synthetic result
	// without executing the tool (e.g. a plan-mode guard), or (zero, false)
	// to run the call normally.
	Interceptor func(types.ToolCall) (types.ExecutionOutput, bool)
}

func NewAgent(cfg *AgentConfig, client llm.ModelClient, environ env.Environment, model string, contextEnabled bool) (*Agent, error) {
	return NewAgentWithSession(cfg, client, environ, model, contextEnabled, nil)
}

// NewAgentWithSession builds an agent on top of s (a resumed session) instead
// of opening a fresh transcript. s.Messages carries the loaded history with
// the system prompt at index 0.
func NewAgentWithSession(cfg *AgentConfig, client llm.ModelClient, environ env.Environment, model string, contextEnabled bool, s *Session) (*Agent, error) {
	if cfg == nil {
		cfg = &AgentConfig{}
	}
	if client == nil {
		return nil, fmt.Errorf("agent: client cannot be nil")
	}
	messages := []types.Message{{Role: types.RoleSystem, Content: SYSTEM_TEMPLATE}}
	if s == nil {
		var err error
		s, err = newSession(model, SYSTEM_TEMPLATE)
		if err != nil {
			return nil, err
		}
	} else {
		messages = s.Messages
	}
	a := &Agent{
		config:      cfg,
		Model:       model,
		ModelClient: client,
		Environment: environ,
		StartTime:   time.Now(),
		Session:     s,
		Messages:    messages,
	}
	if contextEnabled {
		a.Context = agentcontext.New(SYSTEM_TEMPLATE, "", modelTokenLimit)
	}
	return a, nil
}

func (a *Agent) Run(ctx context.Context, task string) (string, error) {
	defer a.Close()
	if a.config.WallTimeLimit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(a.config.WallTimeLimit)*time.Second)
		defer cancel()
	}
	if err := a.appendTask(task); err != nil {
		return "", err
	}
	var resp string
	for a.Steps < a.config.StepLimit && (a.config.CostLimit <= 0 || a.Cost <= a.config.CostLimit) {
		if err := a.compact(ctx); err != nil {
			return "", err
		}
		content, err := a.step(ctx)
		if err != nil {
			return "", err
		}
		if content != "" {
			resp = content
			break
		}
	}
	return resp, nil
}

// SetModel switches the model used for subsequent requests and records the
// change on the session. It is a no-op when the model is already active.
func (a *Agent) SetModel(model string) {
	if a == nil || model == "" || a.Model == model {
		return
	}
	if sw, ok := a.ModelClient.(interface{ SetModel(string) }); ok {
		sw.SetModel(model)
	}
	a.Model = model
	if a.Session != nil {
		a.Session.SetModel(model)
	}
}

// setSystemPrompt rewrites the system message at the front of the history so
// mode switches take effect on the next model call.
func (a *Agent) setSystemPrompt(text string) {
	if len(a.Messages) > 0 && a.Messages[0].Role == types.RoleSystem {
		a.Messages[0].Content = text
	}
	if a.Session != nil {
		a.Session.SetSystemPrompt(text)
	}
}

func (a *Agent) appendMessage(msg types.Message) error {
	if err := a.Session.Append(msg); err != nil {
		return fmt.Errorf("append to session: %w", err)
	}
	a.Messages = append(a.Messages, msg)
	if a.Context != nil {
		a.Context.AddMessage(msg)
	}
	return nil
}

// appendTask records the initial task of a run. With context management the
// task is carried as Context.Task rather than a history entry, so Context.Build
// does not duplicate it.
func (a *Agent) appendTask(task string) error {
	msg := types.Message{Role: types.RoleUser, Content: task}
	if a.Context != nil {
		a.Context.Task = task
		a.Context.State.Goal = task
	}
	if err := a.Session.Append(msg); err != nil {
		return fmt.Errorf("append to session: %w", err)
	}
	a.Messages = append(a.Messages, msg)
	return nil
}

// compact summarizes and trims the conversation once it grows past the model's
// usable token budget. It is a no-op unless context management is enabled.
func (a *Agent) compact(ctx context.Context) error {
	if a.Context == nil {
		return nil
	}
	if !agentcontext.ShouldCompact(a.Context.Build(), a.Context.ModelTokenLimit, a.Context.CompactionRatio) {
		return nil
	}
	resp, err := a.ModelClient.CompleteText(ctx, a.Context.PrepareForCompaction())
	if err != nil {
		return fmt.Errorf("compact context: %w", err)
	}
	a.ModelCalls++
	if resp.Usage != nil {
		a.Cost += resp.Usage.Cost
	}
	if len(resp.Choices) == 0 {
		return fmt.Errorf("compact context: model response has no choices")
	}
	a.Context.ApplySummary(resp.Choices[0].Message.Content)
	return nil
}

func (a *Agent) query(ctx context.Context) (llm.ORChatResponse, error) {
	resp, err := a.ModelClient.CompleteText(ctx, a.getMessages())
	if err != nil {
		return llm.ORChatResponse{}, err
	}
	a.ModelCalls += 1
	if resp.Usage != nil {
		a.Cost += resp.Usage.Cost
	}
	return resp, nil
}

func (a *Agent) getMessages() []types.Message {
	if a.Context != nil {
		return a.Context.Build()
	}
	return a.Messages
}

func (a *Agent) respond(ctx context.Context) (types.Message, error) {
	a.Steps++
	resp, err := a.query(ctx)
	if err != nil {
		return types.Message{}, err
	}
	if len(resp.Choices) == 0 {
		return types.Message{}, fmt.Errorf("agent: model response has no choices")
	}
	choice := resp.Choices[0]
	msg := types.Message{
		Role:      types.RoleAssistant,
		Content:   choice.Message.Content,
		ToolCalls: choice.Message.ToolCalls,
	}
	if err := a.appendMessage(msg); err != nil {
		return types.Message{}, err
	}
	return msg, nil
}

func (a *Agent) executeRuns(ctx context.Context, calls []types.ToolCall) ([]types.ExecutionOutput, error) {
	outputs := make([]types.ExecutionOutput, 0, len(calls))
	for _, call := range calls {
		out := types.ExecutionOutput{}
		if a.Interceptor != nil {
			if synthetic, handled := a.Interceptor(call); handled {
				out = synthetic
			} else {
				out = a.Environment.Execute(ctx, call)
			}
		} else {
			out = a.Environment.Execute(ctx, call)
		}
		outputs = append(outputs, out)
		if err := a.appendMessage(types.Message{
			Role:       types.RoleTool,
			Content:    renderExecution(out),
			ToolCallID: call.ID,
			Name:       call.Function.Name,
		}); err != nil {
			return outputs, err
		}
	}
	return outputs, nil
}

func (a *Agent) step(ctx context.Context) (string, error) {
	msg, err := a.respond(ctx)
	if err != nil {
		return "", err
	}
	if len(msg.ToolCalls) == 0 {
		return msg.Content, nil
	}
	if _, err := a.executeRuns(ctx, msg.ToolCalls); err != nil {
		return "", err
	}
	return "", nil
}

func (a *Agent) prepareMessage(message types.Message) []types.Message {
	if err := a.Session.Append(message); err != nil {
		return nil
	}
	return a.Session.History()
}

func renderExecution(out types.ExecutionOutput) string {
	var b strings.Builder
	b.WriteString(out.Output)
	if out.Error != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(out.Error)
	}
	if out.Code != 0 {
		fmt.Fprintf(&b, "\n[exit code: %d]", out.Code)
	}
	return b.String()
}

func (a *Agent) Close() error {
	if a == nil || a.Session == nil {
		return nil
	}
	return a.Session.Close()
}
