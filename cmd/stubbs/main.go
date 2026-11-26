package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"stubbs/src/agent"
	"stubbs/src/config"
	"stubbs/src/env"
	"stubbs/src/llm"
	"stubbs/src/tools"
	"stubbs/src/tui"
	"stubbs/src/types"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/pflag"
)

const (
	defaultStepLimit = 100
	defaultCostLimit = 1.0
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "stubbs:", err)
		os.Exit(1)
	}
}

func run() error {
	fs := pflag.NewFlagSet("stubbs", pflag.ExitOnError)
	fs.SortFlags = false
	modelF := fs.StringP("model", "m", "", "model to use (overrides config)")
	taskF := fs.StringP("task", "t", "", "task/problem statement; '-' reads stdin")
	costF := fs.Float64P("cost-limit", "c", defaultCostLimit, "cost limit in $ (0 disables)")
	stepsF := fs.IntP("step-limit", "s", defaultStepLimit, "max number of steps")
	yoloF := fs.BoolP("yolo", "y", false, "run in yolo mode (execute without confirmation)")
	humanF := fs.BoolP("human", "H", false, "start in human mode (you type the commands)")
	planF := fs.BoolP("plan", "p", false, "start in plan mode (read-only exploration; the agent proposes a plan for approval)")
	whitelistF := fs.StringSlice("whitelist", nil, "regex whitelist of commands that skip confirmation (confirm mode)")
	workdirF := fs.StringP("workdir", "C", "", "working directory the agent's tools are confined to (default: current directory)")
	readSecretsF := fs.Bool("read-secrets", false, "allow the @ picker to attach .env/secret files")
	outputF := fs.StringP("output", "o", "", "write the run to this JSON file")
	exitNowF := fs.Bool("exit-immediately", false, "don't confirm when the agent wants to finish")
	autoQuitF := fs.Bool("auto-quit", false, "quit automatically when the run ends (benchmark mode; implies --exit-immediately)")
	configWizF := fs.Bool("config", false, "run the configuration wizard and exit")
	versionF := fs.Bool("version", false, "print version and exit")
	fs.Parse(os.Args[1:])

	if *versionF {
		fmt.Println("stubbs dev")
		return nil
	}

	// First-run wizard (or forced with --config). Finally wires up
	// IsConfigured/SaveConfig.
	if *configWizF || !config.IsConfigured() {
		if err := runWizard(); err != nil {
			return err
		}
		if *configWizF {
			return nil
		}
	}
	cfg := config.Load()
	if cfg.APIKey == "" {
		return errors.New("no API key configured — run `stubbs --config` or set STUBBS_API_KEY")
	}
	model := orDefault(orDefault(*modelF, cfg.ActiveModel()), config.DefaultModel)

	task := strings.TrimSpace(*taskF)
	if task == "" && fs.NArg() > 0 {
		task = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	if task == "-" || (task == "" && !stdinIsTTY()) {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read task from stdin: %w", err)
		}
		task = strings.TrimSpace(string(b))
	}

	mode := agent.ModeConfirm
	switch {
	case *planF:
		mode = agent.ModePlan
	case *yoloF:
		mode = agent.ModeYolo
	case *humanF:
		mode = agent.ModeHuman
	}
	workdir := *workdirF
	if workdir == "" {
		if wd, err := os.Getwd(); err == nil {
			workdir = wd
		} else {
			workdir = "."
		}
	}
	if abs, err := filepath.Abs(workdir); err == nil {
		workdir = abs
	}

	registry := types.NewRegistry()
	bashTool := tools.NewBashTool()
	bashTool.Dir = workdir
	bashConfined := false
	if tools.SandboxAvailable("bwrap") {
		bashTool.Confine = true
		bashTool.SandboxHome = filepath.Join(config.ProjectDir, "sandbox-home")
		bashConfined = true
	} else if _, err := exec.LookPath("bwrap"); err == nil {
		fmt.Fprintln(os.Stderr, "stubbs: warning: bubblewrap is installed but cannot create sandboxes; running commands unconfined")
	}
	registry.Register(bashTool)
	client := llm.NewORClient(cfg.APIKey, []string{model}, registry)
	environ := env.NewLocalEnvironment(env.EnvironmentConfig{WorkingDir: workdir, Timeout: 300}, registry)

	iCfg := agent.InteractiveConfig{
		AgentConfig: agent.AgentConfig{
			StepLimit: *stepsF,
			CostLimit: float32(*costF),
		},
		Mode:             mode,
		WhitelistActions: *whitelistF,
		ConfirmExit:      mode == agent.ModeConfirm && !*exitNowF,
		AutoQuit:         *autoQuitF,
		BashConfined:     bashConfined,
		BashTool:         bashTool,
		Workdir:          workdir,
	}

	app := tui.New(tui.Options{
		Model:       model,
		AutoQuit:    *autoQuitF,
		Theme:       cfg.Theme,
		Mode:        mode,
		Workdir:     workdir,
		ReadSecrets: *readSecretsF,
	})
	ia, err := agent.NewInteractiveAgent(iCfg, client, environ, model, app)
	if err != nil {
		return err
	}
	app.SetInterrupt(ia.Interrupt)
	app.SetModeHandler(ia.SetMode)
	app.SetModelHandlers(func() ([]tui.ModelChoice, error) {
		mctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, err := client.ListModels(mctx)
		if err != nil {
			return nil, err
		}
		out := make([]tui.ModelChoice, len(models))
		for i, m := range models {
			out[i] = tui.ModelChoice{ID: m.ID, Name: m.Name}
		}
		return out, nil
	}, func(id string) error {
		ia.SetModel(id) // updates the client, the agent, the session and the header
		return config.SaveModel(id)
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		wg     sync.WaitGroup
		out    string
		runErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		runTask := task
		if runTask == "" {
			t, err := app.AwaitTask()
			if err != nil {
				if errors.Is(err, agent.ErrInterrupted) {
					app.Quit()
					return
				}
				app.Finish("", err)
				return
			}
			if strings.TrimSpace(t) == "" {
				app.Finish("", agent.ErrAborted)
				return
			}
			runTask = t
		} else {
			// CLI-provided task: the TUI didn't echo it, show it now.
			app.ShowUser(runTask)
		}
		out, runErr = ia.Run(ctx, runTask)
		app.Finish(out, runErr)
		if *outputF != "" {
			writeRun(*outputF, ia, out, runErr)
		}
	}()

	tuiErr := app.Run()
	stop()
	wg.Wait()
	printSummary(ia, runErr)
	// A user interrupt (ctrl-c delivered as SIGINT) or a killed program is a
	// normal way to leave the TUI, not an error.
	if tuiErr != nil && !errors.Is(tuiErr, tea.ErrInterrupted) && !errors.Is(tuiErr, tea.ErrProgramKilled) {
		return tuiErr
	}
	switch {
	case runErr == nil, errors.Is(runErr, agent.ErrAborted):
		return nil
	case errors.Is(runErr, agent.ErrLimitsExceeded):
		os.Exit(2)
	}
	return runErr
}

func runWizard() error {
	cfg := config.Load()
	wasConfigured := config.IsConfigured()
	newCfg, err := tui.RunWizard(cfg, cfg.APIKey != "")
	if err != nil {
		return err
	}
	if err := config.SaveConfig(newCfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	if wasConfigured {
		fmt.Println("Config updated:", config.ProjectConfigFile)
	} else {
		fmt.Println("Saved config to", config.ProjectConfigFile)
	}
	return nil
}

func stdinIsTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// writeRun saves a minimal trajectory artifact; the full versioned format is
// a separate gap-analysis item.
func writeRun(path string, a *agent.InteractiveAgent, submission string, runErr error) {
	doc := struct {
		TrajectoryFormat string          `json:"trajectory_format"`
		Model            string          `json:"model"`
		Steps            int             `json:"steps"`
		ModelCalls       int             `json:"model_calls"`
		Cost             float32         `json:"cost"`
		Submission       string          `json:"submission"`
		Error            string          `json:"error,omitempty"`
		Messages         []types.Message `json:"messages"`
	}{
		TrajectoryFormat: "stubbs-trajectory-v1",
		Model:            a.Model,
		Steps:            a.Steps,
		ModelCalls:       a.ModelCalls,
		Cost:             a.Cost,
		Submission:       submission,
		Messages:         a.Messages,
	}
	if runErr != nil {
		doc.Error = runErr.Error()
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "stubbs: marshal output:", err)
		return
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "stubbs: write output:", err)
	}
}

func orDefault(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func printSummary(a *agent.InteractiveAgent, runErr error) {
	fmt.Fprintf(os.Stderr, "stubbs: %s (steps=%d, cost=$%.4f)\n", summarizeRun(runErr), a.Steps, a.Cost)
}

func summarizeRun(err error) string {
	switch {
	case err == nil:
		return "complete"
	case errors.Is(err, agent.ErrAborted):
		return "aborted"
	case errors.Is(err, agent.ErrInterrupted):
		return "interrupted"
	case errors.Is(err, agent.ErrLimitsExceeded):
		return "limits exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "failed"
	}
}
