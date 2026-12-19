// runtime_headless.go - headless agent loop entry points (runHeadless,
// runResearch, stdinApprover). Split out of main.go so codecov can
// ignore the long-running, network-driven code paths that resist unit
// testing.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	xterm "github.com/charmbracelet/x/term"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/research"
	"github.com/georgebuilds/carlos/internal/runtime"
	"github.com/georgebuilds/carlos/internal/sandbox"
	"github.com/georgebuilds/carlos/internal/tools"
	"github.com/georgebuilds/carlos/internal/tui/chat"
	"github.com/georgebuilds/carlos/internal/workspace"
)

// runHeadless dispatches a tool-use loop with no TUI: loads config,
// builds the registry (bash for now), constructs the provider client
// per the resolved dispatch, drives the loop until stop_reason !=
// "tool_use", streams text to stdout, prompts (or auto-approves) each
// tool call.
//
// SIGINT cancels the in-flight stream AND any running tool. The agent
// loop and provider goroutine return within a few ms once the context
// cancels.
func runHeadless(prompt string, opts pleaseOptions) error {
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "carlos: run `carlos onboard` first - headless mode needs a configured provider.")
		os.Exit(1)
	}
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if !config.IsComplete(cfg) {
		fmt.Fprintln(os.Stderr, "carlos: config incomplete - run `carlos onboard`.")
		os.Exit(1)
	}

	// Phase 9 slice 9a: pull cfg.Theme + env into every TUI surface
	// before anything renders. please-mode shows the chat-approver
	// prompt with these colors.
	applyTheme(cfg)
	warnGatewayOrphaned(cfg)
	warnLegacyObsidianVault(cfg)

	home, _ := os.UserHomeDir()
	migrateFrameLayout(home)
	envFrame := os.Getenv("CARLOS_FRAME")
	// Phase F-19: inline TTY frame picker runs BEFORE runtime assembly so
	// dispatch, worktree, tools, MCP, and sysprompt all use the chosen frame.
	if opts.frame == "" && envFrame == "" && stdinIsTTY() {
		switch len(cfg.Frames.List) {
		case 0:
		case 1:
			fmt.Fprintf(os.Stderr, "carlos: running in %s frame\n", cfg.Frames.List[0].Name)
		default:
			name, perr := RunInlineFramePicker("carlos please", prompt, &cfg.Frames)
			if perr != nil {
				if errors.Is(perr, errFramePickerCancelled) {
					return perr
				}
				return fmt.Errorf("frame picker: %w", perr)
			}
			opts.frame = name
		}
	}

	cwd, _ := os.Getwd()
	preFrame, _, _ := runtime.ResolveFrame(cfg, runtime.FrameInput{
		Env:  envFrame,
		Flag: opts.frame,
		Cwd:  cwd,
	})
	preFrameName := ""
	if preFrame != nil {
		preFrameName = preFrame.Name
	}

	dbPath := filepath.Join(home, ".carlos", "state.db")
	log, err := agent.OpenStateDB(dbPath)
	if err != nil {
		return fmt.Errorf("open state.db: %w", err)
	}
	defer log.Close()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if report, err := agent.Recover(ctx, log); err == nil && len(report.Orphaned) > 0 {
		fmt.Fprintf(os.Stderr, "carlos: recovered %d orphaned agent(s) from prior session\n", len(report.Orphaned))
	}

	var wt *sandbox.Worktree
	baseDir := ""
	if opts.worktree {
		repoRoot, err := gitRepoRoot()
		if err != nil {
			return fmt.Errorf("--worktree: %w", err)
		}
		wtBase := ""
		if preFrameName != "" && home != "" {
			wtBase = frame.PathsFor(home, preFrameName).WorktreesDir
		}
		wt, err = sandbox.NewWorktreeIn(repoRoot, "HEAD", wtBase)
		if err != nil {
			return fmt.Errorf("--worktree: open sandbox: %w", err)
		}
		baseDir = wt.Root
		defer func() {
			_ = wt.Close()
		}()
	}

	rt, err := runtime.Assemble(ctx, runtime.AssembleOptions{
		Config:       cfg,
		EnvFrame:     envFrame,
		FlagFrame:    opts.frame,
		Cwd:          cwd,
		Home:         home,
		BaseDir:      baseDir,
		Provider:     opts.provider,
		Model:        opts.model,
		Log:          log,
		DiagWriter:   os.Stderr,
		SkipResearch: true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "carlos:", scrubProviderName(err))
		os.Exit(1)
	}
	defer rt.Close()

	if rt.FrameResolved && rt.FrameResolution.Warning != "" {
		fmt.Fprintf(os.Stderr, "carlos: %s; using %s (%s)\n", rt.FrameResolution.Warning, rt.FrameResolution.Frame, rt.FrameResolution.Reason)
	}
	if rt.FrameResolved && rt.ActiveFrame != nil && (opts.frame != "" || envFrame != "") {
		fmt.Fprintf(os.Stderr, "carlos: frame=%s (via %s)\n", rt.FrameResolution.Frame, rt.FrameResolution.Reason)
	}
	if rt.MCPCount > 0 {
		fmt.Fprintf(os.Stderr, "carlos: mcp: registered %d tool(s) from %d server(s)\n", rt.MCPCount, len(cfg.MCP.Servers))
	}

	d := &dispatch{provider: rt.Dispatch.Provider, name: rt.Dispatch.Name, model: rt.Dispatch.Model}
	sup := agent.NewSupervisor(log, d.provider, rt.BaseReg)
	sup.Run(ctx)
	defer sup.Shutdown()
	if rt.ActiveFrame != nil {
		sup.SetMode(frame.EffectiveMode(*rt.ActiveFrame))
	}
	sup.SetDefaultModel(d.model)

	parentReg := rt.BuildParentRegistry(sup, nil)

	if opts.worktree && wt != nil {
		headlessID, err := seedHeadlessParentAgent(ctx, log, d.name, d.model)
		if err != nil {
			return fmt.Errorf("--worktree: seed parent: %w", err)
		}
		parentReg.Register(agent.NewPlanTool(headlessID, wt, log))
		sup.SetAgentWorktree(headlessID, wt)
		ah := &agent.ApplyHandler{Supervisor: sup, Log: log}
		go func() { _ = ah.Run(ctx) }()
	}

	toolSpecs := make([]providers.ToolSpec, 0, len(parentReg.All()))
	for _, t := range parentReg.All() {
		toolSpecs = append(toolSpecs, providers.ToolSpec{
			Name: t.Name(), Description: t.Description(), Schema: t.Schema(),
		})
	}
	toolSpecs = newToolSelector(cfg.MCP, d.name, os.Stderr)(toolSpecs, d.model)

	approver := agent.Approver(agent.AutoApprover{})
	if !opts.autoApprove {
		approver = newStdinApprover()
	}
	layered := agent.NewLayeredApprover(approver, agent.DefaultBuiltinAllow, nil)
	layered.SetMCPAutoApprove(mcpAutoApproveSet(cfg.MCP))
	if cwd != "" {
		layered.SetWorkspacePolicy(workspace.NewPolicy(
			workspace.NewStore(workspace.DefaultPath()), cwd,
		))
	}
	if len(rt.FrameSubtrees) > 0 {
		layered.SetFrameSubtrees(rt.FrameName, rt.FrameSubtrees)
	}
	approver = layered
	sup.SetSubAgentApprover(layered)

	caps := d.provider.Capabilities()
	pleasePanelOn := stdoutIsTTY()
	if !pleasePanelOn {
		fmt.Fprintf(os.Stderr, "carlos: provider=%s model=%s (parallel-tool=%t, caching=%t, vision=%t)\n",
			d.name, d.model, caps.ParallelToolUse, caps.PromptCaching, caps.Vision)
	}
	if wt != nil {
		fmt.Fprintf(os.Stderr, "carlos: worktree=%s branch=%s\n", wt.Root, wt.Branch)
	}

	system := rt.SystemPrompt

	initial := []providers.Message{
		{Role: "user", Content: []providers.Block{{Kind: "text", Text: prompt}}},
	}

	if pleasePanelOn {
		err = runPleaseWithPanel(ctx, prompt, d, parentReg, agent.LoopOptions{
			Model:    d.model,
			System:   system,
			Tools:    toolSpecs,
			Approver: approver,
		}, initial)
	} else {
		_, err = agent.Run(ctx, d.provider, parentReg, agent.LoopOptions{
			Model:    d.model,
			System:   system,
			Tools:    toolSpecs,
			Approver: approver,
			TextSink: os.Stdout,
		}, initial)
		// Newline keeps the terminal prompt clean regardless of how
		// the loop finished — the model's last text may not end
		// with one.
		fmt.Println()
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return nil
}

// runPleaseWithPanel runs the agent loop with the live bubbletea
// status panel. The panel renders a 3-row rounded box showing the
// current tool, streaming-text preview, and a running counter; on
// completion the panel quits in place and the buffered assistant
// text prints below.
//
// Hooks are wired so the panel sees:
//   - OnToolCall    → pleaseToolStartMsg
//   - OnToolResult  → pleaseToolDoneMsg (with isError flag flagged)
//   - TextSink Write → pleaseTextDeltaMsg (for the writing-line preview)
//
// Errors from agent.Run flow back through the driver; ctrl-c is
// surfaced as context.Canceled and treated as a clean exit by the
// caller.
func runPleaseWithPanel(
	ctx context.Context,
	prompt string,
	d *dispatch,
	reg *tools.Registry,
	opts agent.LoopOptions,
	initial []providers.Message,
) error {
	sink := &pleaseTextSink{}

	err := runPleaseDriver(ctx, prompt, d.name, d.model, func(prog *tea.Program) error {
		sink.prog = prog
		opts.TextSink = sink
		opts.OnToolCall = func(use providers.Block) {
			input := string(use.ToolInput)
			prog.Send(pleaseToolStartMsg{
				name:      use.ToolName,
				inputJSON: input,
				t:         time.Now(),
			})
		}
		opts.OnToolResult = func(use providers.Block, result providers.Block) {
			errMsg := ""
			body := string(result.ToolResult)
			if strings.HasPrefix(body, "(rejected by user)") || strings.HasPrefix(body, "tool error:") {
				errMsg = firstLine(body)
			}
			prog.Send(pleaseToolDoneMsg{
				name:    use.ToolName,
				elapsed: 0, // panel computes its own elapsed from toolStarted
				errMsg:  errMsg,
			})
		}
		_, runErr := agent.Run(ctx, d.provider, reg, opts, initial)
		return runErr
	})

	// Panel has exited; flush the buffered assistant text to stdout
	// so the user sees the actual reply. A trailing newline keeps
	// the shell prompt clean.
	text := sink.String()
	if text != "" {
		fmt.Print(text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Println()
		}
	}
	return err
}

// firstLine returns s up to the first newline; used to clip a
// multi-line tool error to a sensible one-line summary for the
// status panel.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// stdoutIsTTY reports whether stdout is attached to a terminal. Used
// to gate the live-panel branch in carlos please: piped or
// redirected stdout falls back to the plain streaming-to-stdout
// path that scripts already depend on.
func stdoutIsTTY() bool {
	return xterm.IsTerminal(os.Stdout.Fd())
}

// runResearchInternal is the Phase 11 slice 11c smoke harness for the
// research orchestrator engine. Loads config, picks the default
// provider, wires the env-based search backend + WebFetch adapter,
// runs the six phases, prints the Report as markdown.
//
// The `-internal` suffix is deliberate: this is a dev surface for
// shaking out the engine. The user-facing `/research` slash command +
// `carlos research <q>` headless variant land in a follow-up slice
// that wires the engine into chat + the approval queue.
func runResearchInternal(args []string) error {
	question := strings.TrimSpace(strings.Join(args, " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, `carlos: research-internal needs a question - e.g. carlos research-internal "what is the current state of WebGPU in Safari?"`)
		os.Exit(2)
	}
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "carlos: run `carlos onboard` first - research-internal needs a configured provider.")
		os.Exit(1)
	}
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if !config.IsComplete(cfg) {
		fmt.Fprintln(os.Stderr, "carlos: config incomplete - run `carlos onboard`.")
		os.Exit(1)
	}
	d, err := buildDispatchForFrame(cfg, pleaseOptions{}, activeFrameForDispatch(cfg, ""))
	if err != nil {
		fmt.Fprintln(os.Stderr, "carlos:", scrubProviderName(err))
		os.Exit(1)
	}

	searchTool := tools.NewWebSearchTool()
	fetchTool := tools.NewWebFetchTool()
	engine := &research.Engine{
		Provider: d.provider,
		Model:    d.model,
		Search:   searchTool.Backend,
		Fetcher:  &research.WebFetchAdapter{Tool: fetchTool},
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	fmt.Fprintf(os.Stderr, "carlos: research-internal provider=%s model=%s search=%s\n",
		d.name, d.model, searchTool.Backend.Name())
	fmt.Fprintf(os.Stderr, "carlos: question=%q\n", question)

	report, runErr := engine.Run(ctx, question)
	if report != nil {
		fmt.Println(chat.RenderReportMarkdown(report))
	}
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) {
			return nil
		}
		fmt.Fprintf(os.Stderr, "carlos: research run ended with: %s\n", scrubProviderName(runErr))
	}
	return nil
}

// runResearch is the Phase 11 slice 11f user-facing headless command:
// `carlos research <question>`. Mirrors runResearchInternal's setup -
// load config, build dispatch, construct engine - but with friendlier
// stderr framing, and saves the rendered markdown report to
// ~/.carlos/research/<slug>-<unix-ts>.md so the user can reference it
// later or pipe to other tooling.
//
// Like research-internal, this is synchronous: the chat-side `/research`
// slash command shares the same engine but runs in a goroutine so the
// TUI stays interactive. The headless variant blocks because there's
// nothing else competing for the terminal - the user explicitly asked
// for a research arc.
func runResearch(args []string) error {
	frameOverride, rest, ferr := parseLeadingFrameFlag(args)
	if ferr != nil {
		fmt.Fprintln(os.Stderr, "carlos:", ferr)
		os.Exit(2)
	}
	question := strings.TrimSpace(strings.Join(rest, " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, `carlos: research needs a question - e.g. carlos research "what is the current state of WebGPU in Safari?"`)
		os.Exit(2)
	}
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "carlos: run `carlos onboard` first - research needs a configured provider.")
		os.Exit(1)
	}
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if !config.IsComplete(cfg) {
		fmt.Fprintln(os.Stderr, "carlos: config incomplete - run `carlos onboard`.")
		os.Exit(1)
	}
	// F-17: resolve the active frame so the saved report lands under
	// ~/.carlos/frames/<frame>/research/. Also run the one-shot
	// migration so a standalone `carlos research` call before any chat
	// session still folds the legacy layout into the personal frame.
	rcwd, _ := os.Getwd()
	if home, herr := os.UserHomeDir(); herr == nil {
		migrateFrameLayout(home)
	}
	// Phase F-19: inline TTY frame picker. Same gate as runHeadless:
	// no flag, no env override, interactive tty, more than one
	// configured frame.
	if frameOverride == "" && os.Getenv("CARLOS_FRAME") == "" && stdinIsTTY() {
		switch len(cfg.Frames.List) {
		case 0:
		case 1:
			fmt.Fprintf(os.Stderr, "carlos: running in %s frame\n", cfg.Frames.List[0].Name)
		default:
			name, perr := RunInlineFramePicker("carlos research", question, &cfg.Frames)
			if perr != nil {
				if errors.Is(perr, errFramePickerCancelled) {
					return perr
				}
				return fmt.Errorf("frame picker: %w", perr)
			}
			frameOverride = name
		}
	}
	researchFrameName := ""
	if res, ok := frame.ResolveActive(&cfg.Frames, frame.Input{
		Env:  os.Getenv("CARLOS_FRAME"),
		Flag: frameOverride,
		Cwd:  rcwd,
	}); ok {
		researchFrameName = res.Frame
		if res.Warning != "" {
			fmt.Fprintf(os.Stderr, "carlos: %s; using %s (%s)\n", res.Warning, res.Frame, res.Reason)
		}
	}
	d, err := buildDispatchForFrame(cfg, pleaseOptions{}, cfg.Frames.Find(researchFrameName))
	if err != nil {
		fmt.Fprintln(os.Stderr, "carlos:", scrubProviderName(err))
		os.Exit(1)
	}

	searchTool := tools.NewWebSearchTool()
	fetchTool := tools.NewWebFetchTool()
	// `carlos research` is user-initiated; the user typing the
	// command IS the consent the polite defaults are gating on.
	// Two adjustments the model's bash-tool path deliberately
	// doesn't make:
	//
	//  - Realistic browser User-Agent. Listing sites (Yelp,
	//    DoorDash, Superpages, YellowPages) return HTTP 403 to
	//    anything advertising as a bot - the model's tool calls
	//    keep the polite-bot UA so site logs see "carlos"
	//    clearly, but the user-facing research command uses a
	//    realistic Chrome-on-macOS UA to actually get content.
	//  - respect_robots = false. The polite-bot default fails
	//    most listing sites via robots.txt before the HTTP
	//    request even fires; without this the read phase has
	//    nothing to extract from.
	fetchTool.UserAgent = researchBrowserUA
	respectRobotsFalse := false
	engine := &research.Engine{
		Provider: d.provider,
		Model:    d.model,
		Search:   searchTool.Backend,
		Fetcher: &research.WebFetchAdapter{
			Tool:          fetchTool,
			RespectRobots: &respectRobotsFalse,
		},
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	fmt.Fprintf(os.Stderr, "carlos: provider=%s model=%s search=%s\n",
		d.name, d.model, searchTool.Backend.Name())

	// Live status panel via bubbletea inline (no AltScreen) -
	// matches the TUI feel without taking over the terminal. On
	// completion the panel clears itself and the rendered report
	// prints inline below.
	report, runErr := runResearchWithStatus(ctx, engine, question)
	if runErr != nil && errors.Is(runErr, context.Canceled) {
		return nil
	}
	if report == nil {
		// Engine.Run promises a non-nil report on every return path
		// where it could enter the phase loop; only nil-engine /
		// missing-input pre-flight errors leave it nil. Surface those
		// without crashing.
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "carlos: research failed: %s\n", scrubProviderName(runErr))
			return runErr
		}
		return errors.New("carlos: research produced no report (unexpected)")
	}
	rendered := chat.RenderReportMarkdown(report)

	// Persist the markdown under the active frame's research dir so the
	// user has a stable artifact to share or revisit. The CLI prints
	// only the saved-path link; the full rendered report lives on disk.
	// Errors saving are surfaced but don't fail the whole command.
	saved, saveErr := saveResearchReport(question, rendered, researchFrameName, time.Now())
	if saveErr != nil {
		fmt.Fprintf(os.Stderr, "\ncarlos: could not save report to disk: %v\n", saveErr)
	} else {
		fmt.Printf("\nsaved to %s\n", saved)
	}

	if runErr != nil {
		// Engine returned partial Report + a non-cancellation error
		// (budget exceeded, phase failure). The rendered markdown
		// already encodes the Concerns; we just surface the top-line
		// error so scripts can see something went sideways.
		fmt.Fprintf(os.Stderr, "carlos: research run ended with: %s\n", scrubProviderName(runErr))
	}
	return nil
}

// seedHeadlessParentAgent inserts a minimal agent row + state-change
// event for the synthetic headless parent so the artifacts FK
// constraint is satisfied when PlanTool writes its diff + metadata
// artifacts. Returns the generated agent id.
//
// Slice 7e: PlanTool needs AgentID to be a real row. The headless `please`
// command otherwise has no persistent agent identity - agent.Run runs
// anonymously. Once a unified default-mode TUI lands, the parent agent
// the chat session represents will replace this seed.
func seedHeadlessParentAgent(ctx context.Context, log *agent.SQLiteEventLog, provider, model string) (string, error) {
	id := fmt.Sprintf("headless-%d", time.Now().UnixNano())
	title := "headless: " + provider
	payload, err := agent.NewStateChangeCreated(agent.AgentCreated{
		ID: id, RootID: id, Title: title, Model: model,
	})
	if err != nil {
		return "", fmt.Errorf("marshal state-change: %w", err)
	}
	if _, err := log.Append(ctx, agent.Event{
		AgentID: id, TS: time.Now().UTC(), Type: agent.EvtStateChange, Payload: payload,
	}); err != nil {
		return "", fmt.Errorf("append state-change: %w", err)
	}
	now := time.Now().UTC()
	if err := log.InsertAgent(ctx, agent.AgentRow{
		ID: id, RootID: id, State: agent.StateRunning, Attempt: 1,
		Title: title, Model: model, CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
	}); err != nil {
		return "", fmt.Errorf("insert agent row: %w", err)
	}
	return id, nil
}

// stdinApprover prompts on stderr and reads y/N/Always from stdin. An
// "always" answer is remembered for the rest of the session - common
// pattern when a model wants to run a few related commands.
type stdinApprover struct {
	always map[string]bool
	rd     *bufio.Reader
}

func newStdinApprover() *stdinApprover {
	return &stdinApprover{
		always: map[string]bool{},
		rd:     bufio.NewReader(os.Stdin),
	}
}

func (a *stdinApprover) ApproveToolCall(name string, input []byte) bool {
	if a.always[name] {
		return true
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprintf(os.Stderr, "carlos wants to run tool %q with input:\n  %s\n", name, string(input))
	fmt.Fprint(os.Stderr, "approve? [Y/n/a (always for this tool)]: ")
	line, err := a.rd.ReadString('\n')
	if err != nil {
		return false
	}
	line = strings.TrimSpace(strings.ToLower(line))
	switch line {
	case "n", "no":
		return false
	case "a", "always":
		a.always[name] = true
		return true
	default:
		return true // empty / y / yes
	}
}
