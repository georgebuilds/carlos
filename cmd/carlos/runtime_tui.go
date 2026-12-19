// runtime_tui.go - TUI bootstrap entry points (runDefault, runOnboard,
// dev-aid commands). Split out of main.go so codecov can ignore the
// bubbletea program boundaries that resist unit testing.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/farewell"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/research"
	"github.com/georgebuilds/carlos/internal/runtime"
	"github.com/georgebuilds/carlos/internal/tools"
	"github.com/georgebuilds/carlos/internal/tui"
	"github.com/georgebuilds/carlos/internal/tui/chat"
	"github.com/georgebuilds/carlos/internal/tui/chatglue"
	"github.com/georgebuilds/carlos/internal/tui/manage"
	"github.com/georgebuilds/carlos/internal/tui/onboarding"
	"github.com/georgebuilds/carlos/internal/usershell"
	"github.com/georgebuilds/carlos/internal/workspace"
)

// runOnboard runs the onboarding flow and persists the resulting config.
// If force is true (carlos onboard), prompts before overwriting an existing
// config. If force is false (auto-trigger), runs unconditionally.
//
// only, when non-empty, restricts the flow to a single screen (see
// onboardScreenByName). The existing config is loaded and merged so the
// sub-flow only edits its slice - the rest of the config rounds-trips
// untouched.
//
// A ctrl-c during the flow returns onboarding.ErrAborted, which we treat as
// a clean exit (code 0, no message) - the user opted out, no half-written
// state should remain.
func runOnboard(force bool, only string) error {
	// Onboarding runs BEFORE the config exists, so apply with nil
	// (env-only autodetect: NO_COLOR + COLORFGBG). The post-onboarding
	// chat/manage paths re-apply with the user's saved Theme settings.
	applyTheme(nil)
	path := config.DefaultPath()
	if only == "" && force && config.Exists(path) {
		if !confirmOverwrite(path) {
			fmt.Println("Aborted; existing config left in place.")
			return nil
		}
	}
	var flow *onboarding.Flow
	if only != "" {
		f, err := buildOnboardOnlyFlow(only, path)
		if err != nil {
			return err
		}
		flow = f
	} else {
		flow = onboarding.New()
	}
	cfg, err := flow.Run()
	if err != nil {
		if errors.Is(err, onboarding.ErrAborted) {
			return nil
		}
		return err
	}
	if err := config.Save(path, cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	if cfg.Daemon.Enabled {
		// We record the preference here; the platform unit install
		// (launchd / systemd) happens behind `carlos daemon enable`
		// because it may need to ask the user about an autostart slot.
		fmt.Fprintln(os.Stderr,
			"note: daemon preference saved - run `carlos daemon enable` to install the autostart unit.")
	}
	if only != "" {
		// Partial re-onboard: don't drop into the chat TUI - the user
		// was editing a single screen and likely wants to verify by
		// hand. Print the config path and return.
		fmt.Fprintln(os.Stderr, "config updated:", path)
		return nil
	}
	// Drop straight into the TUI so the user doesn't have to re-launch
	// to start working. This mirrors what the default-mode path does
	// when config already exists. Fresh-session - onboarding just
	// finished, the user's first launch deserves a clean slate.
	return runDefault(cfg, "")
}

// runDefault is the no-args TUI entrypoint: opens ~/.carlos/state.db,
// reuses or seeds the persistent default agent, wires chatglue.Loop so
// the configured provider drives the assistant turns, and runs the unified
// root tui.App hosting chat, manage (/agents), and in-place /resume inside a
// single Bubbletea program.
func runDefault(cfg *config.Config, sessionID string) error {
	// Slice 9f: opt-in boot trace (CARLOS_BOOT_TRACE=1). nil when the
	// env var is unset; every method no-ops on nil. The zero point is
	// package init (see bootTraceProcessStart); by the time we're here
	// main() has parsed flags + loaded config, hence the mark's name.
	trace := bootTraceFromEnv()
	trace.Mark("config_loaded")
	cfgStore := config.NewStore(config.DefaultPath(), cfg)
	// Phase 9 slice 9a: load the user's theme before anything renders.
	applyTheme(cfg)
	// Farewell panel collects end-of-session notes (daemon-orphan,
	// frame migration, brew update available) and renders one
	// bordered box on stderr after the TUI tears down. Pre-TUI bare
	// stderr lines would otherwise be hidden under the alt-screen
	// and only surface as visual noise next to the post-exit shell
	// prompt; routing them through the panel turns them into a
	// clean sign-off instead.
	panel := farewell.New()
	defer printFarewell(panel, cfg.UserName)
	// Defers run LIFO: the brew check fires before printFarewell so
	// the ⬆️ row, when present, lands in the same rendered box as
	// the rest of the end-of-session notes. We probe at EXIT (not
	// startup) so a slow `brew outdated` only delays the goodbye
	// box, not the boot — the user is already on their way out and
	// the timeout is the same 2s ceiling.
	defer checkBrewAtExit(panel)
	queueGatewayOrphaned(cfg, panel)
	queueLegacyObsidianVault(cfg, panel)
	home, _ := os.UserHomeDir()
	queueFrameMigration(home, panel)
	dbPath := filepath.Join(home, ".carlos", "state.db")
	log, err := agent.OpenStateDB(dbPath)
	if err != nil {
		return fmt.Errorf("open state.db: %w", err)
	}
	defer log.Close()
	trace.Mark("db_open")

	// Best-effort diagnostics sink: rare connection/prune warnings go to
	// ~/.carlos/carlos.log so they never corrupt the alt-screen frame.
	// Falls back to io.Discard when home is unresolved or the file can't
	// be opened. User-facing startup messages go in `notices` instead and
	// render as TUI banner lines via chat.WithStartupNotices.
	diagWriter, diagCleanup := openDiagLog(home)
	defer diagCleanup()
	// Keep usershell's warning sink off the terminal frame too.
	prevUsershellLog := usershell.SetErrLog(diagWriter)
	defer usershell.SetErrLog(prevUsershellLog)
	var notices []string

	// Slice 9f: the janitor prune runs on a background goroutine (see
	// janitor.go). The Wait defer is registered AFTER the log.Close +
	// diagCleanup defers above, so - defers being LIFO - it runs BEFORE
	// them: the DB handle and diag sink outlive the goroutine. The
	// signal-context cancel defer below is registered later still and
	// therefore fires first, so a prune wedged on a sick DB gets its
	// query cancelled instead of hanging process exit.
	var janitor janitorTracker
	defer janitor.Wait()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cwd, _ := os.Getwd()
	rt, err := runtime.Assemble(ctx, runtime.AssembleOptions{
		ConfigStore: cfgStore,
		EnvFrame:    os.Getenv("CARLOS_FRAME"),
		Cwd:         cwd,
		Home:        home,
		Log:         log,
		DiagWriter:  diagWriter,
	})
	if err != nil {
		return err
	}
	defer rt.Close()
	trace.Mark("dispatch_ready")

	if report, err := agent.Recover(ctx, log); err == nil && len(report.Orphaned) > 0 {
		notices = append(notices, fmt.Sprintf("recovered %d orphaned agent(s) from prior session", len(report.Orphaned)))
	}

	defaultAgentID := sessionID
	if defaultAgentID == "" {
		minted, err := mintSessionID(time.Now().UTC())
		if err != nil {
			return fmt.Errorf("mint session id: %w", err)
		}
		defaultAgentID = minted
	}
	createdNew, err := ensureDefaultAgent(ctx, log, defaultAgentID, rt.Dispatch.Name, rt.Dispatch.Model, cfg.UserName)
	if err != nil {
		return err
	}
	trace.Mark("agent_ready")
	if createdNew {
		janitor.Start(ctx, log, diagWriter)
	}

	if rt.MCPCount > 0 {
		notices = append(notices, fmt.Sprintf("mcp: registered %d tool(s) from %d server(s)", rt.MCPCount, len(cfg.MCP.Servers)))
	}
	notices = append(notices, rt.ProjectWarnings...)
	if rt.FrameResolved && rt.FrameResolution.Warning != "" {
		notices = append(notices, fmt.Sprintf("%s; using %s (%s)", rt.FrameResolution.Warning, rt.FrameResolution.Frame, rt.FrameResolution.Reason))
	}

	mcpAvail := newMCPAvailability(cfg.MCP)
	mcpAvail.setFrame(cfg.MCP, rt.FrameName)
	toolSelector := runtime.NewToolSelectorDynamic(mcpAvail, rt.LiveProviderName, diagWriter)
	connectedMCP := connectedSet(rt.MCPServers)

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.Run(ctx)
	defer sup.Shutdown()
	sup.StartHeartbeat(ctx, defaultAgentID)

	// Phase U + background bash: construct shellMgr and bgShell BEFORE
	// BuildParentRegistry and loop.Start so parentReg receives its own value
	// copies of BashTool/BashOutput/KillShell atomically and sub-agents stay
	// isolated on synchronous bash.
	usershellFrame := rt.FrameName
	if usershellFrame == "" {
		usershellFrame = frame.DefaultPersonalName
	}
	shellOpts := usershell.Options{Log: log, FrameName: usershellFrame}
	if home != "" {
		shellOpts.OutputDir = frame.PathsFor(home, usershellFrame).JobsDir
	} else if uhome, herr := os.UserHomeDir(); herr == nil {
		shellOpts.OutputDir = frame.PathsFor(uhome, usershellFrame).JobsDir
	}
	shellMgr := usershell.New(shellOpts)
	defer shellMgr.Close()
	bgShell := usershell.NewBackgroundDispatcher(shellMgr)
	go func() {
		completions, unsub := shellMgr.SubscribeCompletions()
		defer unsub()
		for {
			select {
			case <-ctx.Done():
				return
			case snap, ok := <-completions:
				if !ok {
					return
				}
				owner, isAgent := bgShell.OwnerOf(snap.ID)
				if !isAgent || owner == "" {
					continue
				}
				payload, _ := json.Marshal(agent.BackgroundCompletePayload{JobID: snap.ID})
				_, _ = log.Append(ctx, agent.Event{
					AgentID: owner,
					TS:      time.Now().UTC(),
					Type:    agent.EvtBackgroundComplete,
					Payload: payload,
				})
			}
		}
	}()

	parentReg := rt.BuildParentRegistry(sup, bgShell)

	src := chat.NewMemTextSource()
	approver := chat.NewTUIApprover()
	defer approver.Close()
	layered := agent.NewLayeredApprover(approver, agent.DefaultBuiltinAllow, nil)
	layered.SetMCPAutoApprove(mcpAutoApproveSet(cfg.MCP))
	var trustPolicy *workspace.Policy
	if cwd != "" {
		trustPolicy = workspace.NewPolicy(
			workspace.NewStore(workspace.DefaultPath()), cwd,
		)
		layered.SetWorkspacePolicy(trustPolicy)
	}
	if len(rt.FrameSubtrees) > 0 {
		layered.SetFrameSubtrees(rt.FrameName, rt.FrameSubtrees)
	}
	sup.SetSubAgentApprover(layered)

	if rt.Dispatch != nil {
		sup.SetDefaultModel(rt.Dispatch.Model)
	}

	ctrl := &tuiRuntimeController{
		ctx:             ctx,
		cfgStore:        cfgStore,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        mcpAvail,
		toolSelector:    toolSelector,
		log:             log,
		src:             src,
		defaultAgentID:  defaultAgentID,
		cwd:             cwd,
		liveSystem:      rt.SystemPrompt,
		activeFrameName: rt.FrameName,
	}

	mcpStatusFn := func() []chat.MCPServerStatus {
		snap := cfgStore.Snapshot()
		fn := buildMCPStatusFn(snap.MCP, ctrl.liveFrameName(), rt.MCPServers, parentReg)
		if fn == nil {
			return nil
		}
		return fn()
	}

	var activeFrame frame.Frame
	frameUI := chat.FrameUI{}
	if rt.ActiveFrame != nil {
		activeFrame = *rt.ActiveFrame
		sup.SetMode(frame.EffectiveMode(activeFrame))
		frameUI = chat.FrameUI{
			Active:    activeFrame.Name,
			Glyph:     activeFrame.Glyph,
			Accent:    activeFrame.Accent,
			Mode:      frame.EffectiveMode(activeFrame),
			Available: cfg.Frames.Names(),
			SwitchActive: func(name string) error {
				return ctrl.switchActive(name)
			},
			SwitchMode: func(mode string) error {
				targetFrame := ctrl.liveFrameName()
				if targetFrame == "" {
					targetFrame = activeFrame.Name
				}
				if _, err := switchFrameModeInStore(cfgStore, targetFrame, mode); err != nil {
					return err
				}
				sup.SetMode(mode)
				return nil
			},
			Capabilities: extractCapabilityBackends(activeFrame),
			MatchCwd: func(cwd string) string {
				snap := cfgStore.Snapshot()
				res, ok := frame.ResolveActive(&snap.Frames, frame.Input{Cwd: cwd})
				if !ok {
					return ""
				}
				if res.Reason != frame.ReasonCwdHintExact && res.Reason != frame.ReasonCwdHintMultiple {
					return ""
				}
				curFrame := ctrl.liveFrameName()
				if curFrame == "" {
					curFrame = activeFrame.Name
				}
				if res.Frame == curFrame {
					return ""
				}
				return res.Frame
			},
			AddFrame: func(f frame.Frame) error {
				_, err := addFrameInStore(cfgStore, f)
				return err
			},
			RefreshAvailable: func() []string {
				snap, err := cfgStore.Reload()
				if err != nil {
					snap = cfgStore.Snapshot()
				}
				return snap.Frames.Names()
			},
			PersonalTemplate: func() frame.Frame {
				snap := cfgStore.Snapshot()
				if p := snap.Frames.Find(frame.DefaultPersonalName); p != nil {
					return *p
				}
				return frame.Frame{}
			},
			Identity: rt.LiveIdentity,
			LookupFrame: func(name string) (chat.FrameUIUpdate, bool) {
				snap := cfgStore.Snapshot()
				f := snap.Frames.Find(name)
				if f == nil {
					return chat.FrameUIUpdate{}, false
				}
				return chat.FrameUIUpdate{
					Glyph:        f.Glyph,
					Accent:       f.Accent,
					Mode:         frame.EffectiveMode(*f),
					Capabilities: extractCapabilityBackends(*f),
				}, true
			},
			SwitchModel: func(provider, model string) (string, string, error) {
				return ctrl.swapModel(provider, model)
			},
			ModelCompletions: func(partial string) []string {
				return modelCompletionsFor(cfgStore.Snapshot(), partial)
			},
			SkillsCatalog: func() []chat.SkillCatalogEntry {
				if rt.SkillsLib == nil {
					return nil
				}
				curFrame := ctrl.liveFrameName()
				if curFrame == "" {
					curFrame = activeFrame.Name
				}
				out := make([]chat.SkillCatalogEntry, 0)
				for _, s := range rt.SkillsLib.ForFrame(curFrame) {
					if s == nil {
						continue
					}
					out = append(out, chat.SkillCatalogEntry{
						Name:        s.Name,
						Description: s.Description,
						Backend:     s.Backend,
					})
				}
				return out
			},
		}
	}

	loop := chatglue.NewLoop(chatglue.Config{
		Provider:   rt.Dispatch.Provider,
		Model:      rt.Dispatch.Model,
		Tools:      parentReg,
		Approver:   layered,
		System:     ctrl.liveSystemPrompt(),
		ToolSelect: toolSelector,
	}, log, src, defaultAgentID)
	if err := loop.Start(ctx); err != nil {
		return err
	}
	ctrl.setLiveLoop(loop)
	defer func() {
		if l := ctrl.getLiveLoop(); l != nil {
			l.Stop()
		}
	}()
	// Phase U S7: separate ~/.carlos/shell-history file walked via
	// ↑/↓ in shell mode. Created lazily on first Add; reads on
	// startup so previous-session entries are available.
	shellHistory := usershell.NewHistory("")

	// Inline sub-agent panel: bridge the supervisor's per-parent
	// children map into the small ChildrenView the chat polls. The
	// adapter closes over sup + the chat-default agent id so the
	// chat doesn't need to know either; if the chat ever runs
	// against a non-default parent id the adapter can be rebuilt.
	childrenView := chat.ChildrenViewFunc(func() []chat.ChildSnapshot {
		snaps := sup.SnapshotChildrenOf(ctx, ctrl.liveAgentID())
		if len(snaps) == 0 {
			return nil
		}
		out := make([]chat.ChildSnapshot, 0, len(snaps))
		for _, s := range snaps {
			out = append(out, chat.ChildSnapshot{
				AgentID:   s.AgentID,
				State:     s.State,
				LastEvent: s.Title,
				LastTool:  s.LastTool,
				Spend:     chat.ChildSpend{Tokens: s.Tokens, Cents: s.CostCents},
				StartedAt: s.StartedAt,
			})
		}
		return out
	})

	// Boot cap notice, computed once against parentReg (the registry the loop
	// actually caps: baseReg + the agent tool + background-shell tools), so the
	// exposed count matches what is advertised per turn.
	if n := capNotice(rt.Dispatch.Name, rt.Dispatch.Model, exposedToolCount(parentReg, cfg.MCP)); n != "" {
		notices = append(notices, n)
	}

	buildChat := func(agentID string, initial bool) *chat.Model {
		snap := cfgStore.Snapshot()
		fui := frameUI
		if fui.Active != "" {
			fui.Available = snap.Frames.Names()
			if liveName := ctrl.liveFrameName(); liveName != "" {
				fui.Active = liveName
				if f := snap.Frames.Find(liveName); f != nil {
					fui.Glyph = f.Glyph
					fui.Accent = f.Accent
					fui.Mode = frame.EffectiveMode(*f)
					fui.Capabilities = extractCapabilityBackends(*f)
				}
			}
		}
		opts := []chat.Option{
			chat.WithHosted(),
			chat.WithTUIApprover(approver),
			chat.WithConfigStore(cfgStore),
			chat.WithUserName(snap.UserName),
			chat.WithMCPManager(&mcpManager{
				store:       cfgStore,
				reg:         parentReg,
				connected:   connectedMCP,
				avail:       mcpAvail,
				dispatch:    rt.LiveIdentity,
				activeFrame: ctrl.liveFrameName,
				reapprove:   func() { layered.SetMCPAutoApprove(mcpAutoApproveSet(cfgStore.Snapshot().MCP)) },
			}),
			chat.WithInterrupter(func() bool {
				if l := ctrl.getLiveLoop(); l != nil {
					return l.Interrupt()
				}
				return false
			}),
			chat.WithSummarizer(rt.LiveSummarizer()),
			chat.WithUserShell(shellMgr),
			chat.WithShellHistory(shellHistory),
			chat.WithChildrenView(childrenView),
			chat.WithVisionProbe(func() bool {
				return rt.LiveCapabilities().Vision
			}),
			chat.WithVaultPath(snap.Vault.Path),
			chat.WithDiagWriter(diagWriter),
			chat.WithMCPStatus(mcpStatusFn),
		}
		if fui.Active != "" {
			opts = append(opts, chat.WithFrame(fui))
		}
		if trustPolicy != nil {
			opts = append(opts, chat.WithWorkspacePolicy(trustPolicy))
		}
		if rt.LiveResearchEngine().Engine() != nil {
			opts = append(opts, chat.WithResearchEngine(rt.LiveResearchEngine()))
			opts = append(opts, chat.WithResearchSpawner(chat.SpawnFunc(
				func(ctx context.Context, q string) (string, <-chan research.ResearchResult, error) {
					return rt.LiveResearchEngine().Spawn(ctx, log, q)
				},
			)))
			opts = append(opts, chat.WithPreflightFunc(rt.LivePreflight))
		}
		if initial {
			opts = append(opts, chat.WithStartupNotices(notices))
			if trace != nil {
				opts = append(opts, chat.WithFirstRenderHook(func() {
					trace.Finish("first_frame")
				}))
			}
		}
		return chat.New(log, agentID, src, opts...)
	}

	buildManage := func() *manage.Model {
		return manage.New(manage.NewSQLiteSnapshotSource(log), log, sup).WithHosted()
	}

	switchSession := func(picked string) (*chat.Model, error) {
		createdNew, err := ctrl.resumeSession(picked)
		if err != nil {
			return nil, err
		}
		if createdNew {
			// Picking a zero-event session takes the brand-new
			// branch, which fired the janitor pre-9f too. Keep
			// the cadence identical, just async.
			janitor.Start(ctx, log, diagWriter)
		}
		return buildChat(picked, false), nil
	}

	app := tui.New(
		tui.WithChat(buildChat(ctrl.liveAgentID(), true)),
		tui.WithManageFactory(buildManage),
		tui.WithSessionSwitcher(switchSession),
	)
	if err := app.Run(); err != nil {
		return fmt.Errorf("tui: %w", err)
	}
	return nil
}

// prepareResumedLoop seeds/refreshes the target session row and starts its
// replacement chatglue.Loop using launch.
func prepareResumedLoop(
	ctx context.Context,
	log *agent.SQLiteEventLog,
	picked, providerName, userName string,
	loopCfg chatglue.Config,
	launch func(chatglue.Config, string) (*chatglue.Loop, error),
) (*chatglue.Loop, bool, error) {
	createdNew, err := ensureDefaultAgent(ctx, log, picked, providerName, loopCfg.Model, userName)
	if err != nil {
		return nil, false, fmt.Errorf("resume %s: %w", picked, err)
	}
	newLoop, err := launch(loopCfg, picked)
	if err != nil {
		return nil, createdNew, fmt.Errorf("resume %s: start loop: %w", picked, err)
	}
	return newLoop, createdNew, nil
}

// switchResumedSession transitions the interactive TUI from oldAgentID to
// picked: refreshes/seeds the resumed agent row, starts a fresh chatglue.Loop
// with the active frame's config, stops the previous loop and its heartbeat,
// and begins heartbeating the resumed session.
func switchResumedSession(
	ctx context.Context,
	log *agent.SQLiteEventLog,
	sup *agent.Supervisor,
	src chatglue.TextSource,
	oldLoop *chatglue.Loop,
	oldAgentID, picked string,
	providerName, userName string,
	loopCfg chatglue.Config,
) (*chatglue.Loop, bool, error) {
	newLoop, createdNew, err := prepareResumedLoop(ctx, log, picked, providerName, userName, loopCfg,
		func(cfg chatglue.Config, id string) (*chatglue.Loop, error) {
			nl := chatglue.NewLoop(cfg, log, src, id)
			if err := nl.Start(ctx); err != nil {
				return nil, err
			}
			return nl, nil
		},
	)
	if err != nil {
		return nil, createdNew, err
	}
	if oldLoop != nil {
		oldLoop.Stop()
	}
	if oldAgentID != "" && oldAgentID != picked {
		sup.StopHeartbeat(oldAgentID)
	}
	sup.StartHeartbeat(ctx, picked)
	return newLoop, createdNew, nil
}

// openDiagLog opens <home>/.carlos/carlos.log for append as a
// best-effort diagnostics sink while the TUI owns the terminal. It
// returns the writer plus a cleanup func the caller must defer. On ANY
// error (including an empty home) it returns (io.Discard, no-op): it
// NEVER returns os.Stderr, because a stray write to stderr corrupts the
// alt-screen frame the chat program is painting. The cleanup is always
// safe to call - it's a no-op when the writer is io.Discard.
func openDiagLog(home string) (io.Writer, func()) {
	noop := func() {}
	if home == "" {
		return io.Discard, noop
	}
	path := filepath.Join(home, ".carlos", "carlos.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return io.Discard, noop
	}
	return f, func() { _ = f.Close() }
}

// ensureDefaultAgent seeds the agent row + state-change event for the
// stable default-mode agent id (first run), OR refreshes the row's
// state + heartbeat (subsequent runs). The refresh path matters
// because Recover orphans any non-terminal agent whose heartbeat is
// stale, and the chat-default agent is always stale at startup -
// there's no per-process supervisor heartbeat ticker for it. Without
// the refresh, every restart shows the chat header stuck on
// `[orphaned]`.
//
// The projection-only refresh (no state-change event in the log) is
// deliberate for the default chat agent: orphaned is terminal in the
// state machine, so there's no legal Transition out of it. The chat
// agent isn't a sub-agent with a meaningful lifecycle - it's a
// conversation handle. Direct projection edits are the right hammer.
//
// Returns created=true when the brand-new branch ran (the id had no
// events and a fresh row was seeded). Slice 9f: callers use that flag
// to kick the empty-orphan janitor (startJanitorPrune) in the
// background - the prune used to run inline here and was the only
// unbounded pre-frame cost on the boot path.
func ensureDefaultAgent(ctx context.Context, log *agent.SQLiteEventLog, id, provider, model, userName string) (created bool, err error) {
	return ensureDefaultAgentWithTitle(ctx, log, id, provider, model, userName, "")
}

func ensureDefaultAgentWithTitle(ctx context.Context, log *agent.SQLiteEventLog, id, provider, model, userName, title string) (created bool, err error) {
	now := time.Now().UTC()
	existing, err := log.Read(ctx, id, 0)
	if err != nil {
		return false, fmt.Errorf("read existing: %w", err)
	}
	if len(existing) > 0 {
		// Resume path: chat's in-memory projection replays the FULL
		// event log on backfill, so a previous-run heartbeat-lost →
		// orphaned event sticks unless we append a follow-up
		// transition event the projection respects. We bypass the
		// state machine's terminal-state guard (orphaned would
		// refuse Transition()) by writing the event directly - the
		// projection's Apply() is permissive about transition source
		// state, which is exactly what we want here. The chat-default
		// agent isn't a sub-agent with a meaningful lifecycle; it's
		// a conversation handle the user resumes.
		payload, err := agent.NewStateChangeTransition(agent.StateRunning)
		if err != nil {
			return false, fmt.Errorf("marshal resume transition: %w", err)
		}
		if _, err := log.Append(ctx, agent.Event{
			AgentID: id, TS: now, Type: agent.EvtStateChange, Payload: payload,
		}); err != nil {
			return false, fmt.Errorf("append resume transition: %w", err)
		}
		// Keep the projection cache (agents table) in sync so
		// manage's roster shows the right state too.
		if err := log.UpdateAgentState(ctx, id, agent.StateRunning, now); err != nil {
			return false, fmt.Errorf("refresh agent state: %w", err)
		}
		if err := log.UpdateHeartbeat(ctx, id, now); err != nil {
			return false, fmt.Errorf("refresh agent heartbeat: %w", err)
		}
		return false, nil
	}
	if title == "" {
		title = "chat with " + userName + " (" + provider + ")"
	}
	payload, err := agent.NewStateChangeCreated(agent.AgentCreated{
		ID: id, RootID: id, Title: title, Model: model,
	})
	if err != nil {
		return false, err
	}
	if _, err := log.Append(ctx, agent.Event{
		AgentID: id, TS: now, Type: agent.EvtStateChange, Payload: payload,
	}); err != nil {
		return false, err
	}
	// Created leaves the projection in StateSpawning. Append the
	// transition to Running immediately so the chat header reflects
	// "active" instead of staying stuck at "◐ spawning" forever.
	// Same recipe the resume branch above uses - without this, every
	// fresh Phase R session showed the wrong badge.
	trans, err := agent.NewStateChangeTransition(agent.StateRunning)
	if err != nil {
		return false, fmt.Errorf("marshal initial transition: %w", err)
	}
	if _, err := log.Append(ctx, agent.Event{
		AgentID: id, TS: now, Type: agent.EvtStateChange, Payload: trans,
	}); err != nil {
		return false, fmt.Errorf("append initial transition: %w", err)
	}
	if err := log.InsertAgent(ctx, agent.AgentRow{
		ID: id, RootID: id, State: agent.StateRunning, Attempt: 1,
		Title: title, Model: model, CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
	}); err != nil {
		return false, err
	}
	// Brand-new thread. The empty-orphan janitor that used to run
	// inline here moved to janitor.go (slice 9f); callers kick it in
	// the background when created=true, preserving the exact same
	// fire-on-fresh-session cadence without blocking the first frame.
	return true, nil
}

// $TMPDIR/carlos-chat-devaid/state.db, seeds a sample agent if the log
// is empty, and drops into the chat TUI so the read-only viewer + input
// + slash dispatch can all be exercised by hand.
//
// Reasons this is dev-only:
//
//   - The default-mode TUI (carlos with no args) is owned by a later
//     slice and will compose chat + manage + plan into one Program.
//   - No provider dispatch happens here; submitted user messages just
//     land in the log. There's nobody listening on the other side.
//   - Slice 1f wires the real TextSource and the agent-loop seam; until
//     then, the assistant pane is empty.
//
// We mark the surface with a banner on stderr so anyone running it
// remembers it's a smoke harness, not the product.
func runChatDevAid() error {
	// Dev-aid: no cfg on disk; use env-only autodetect.
	applyTheme(nil)
	dir := filepath.Join(os.TempDir(), "carlos-chat-devaid")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("dev-aid mkdir: %w", err)
	}
	dbPath := filepath.Join(dir, "state.db")
	log, err := agent.OpenSQLiteEventLog(dbPath)
	if err != nil {
		return fmt.Errorf("dev-aid open log: %w", err)
	}
	defer log.Close()

	const agentID = "01HVDEVDEVDEVDEVDEVDEVDEV1"
	// Seed once: if the log already has events for this id, skip.
	existing, err := log.Read(context.Background(), agentID, 0)
	if err != nil {
		return fmt.Errorf("dev-aid read: %w", err)
	}
	if len(existing) == 0 {
		if err := seedChatDevAid(log, agentID); err != nil {
			return fmt.Errorf("dev-aid seed: %w", err)
		}
	}

	fmt.Fprintln(os.Stderr, "carlos: chat dev-aid - Slice 1e smoke harness, not a public surface.")
	fmt.Fprintf(os.Stderr, "carlos:   db = %s\n", dbPath)
	fmt.Fprintf(os.Stderr, "carlos:   agent_id = %s\n", agentID)
	fmt.Fprintln(os.Stderr, "carlos:   ctrl-c to quit; /help inside the TUI for commands.")

	src := chat.NewMemTextSource()
	src.Append(agentID, "(no real provider wired yet - Slice 1f will plug in the stream.)")
	m := chat.New(log, agentID, src)
	if _, err := m.Run(); err != nil {
		return fmt.Errorf("dev-aid run: %w", err)
	}
	// Slice 7g: /agents inside chat sets OpenManageRequested(); honor
	// it by relaunching into the manage TUI. Dev-aid limitation: chat
	// and manage use different smoke-harness DBs, so the chat agent
	// won't appear in manage's roster - the swap mechanism still
	// exercises end-to-end; the shared-DB version lands with the
	// unified default-mode TUI.
	if m.OpenManageRequested() {
		fmt.Fprintln(os.Stderr, "carlos: /agents - switching to manage TUI.")
		return runManageDevAid()
	}
	return nil
}

// runManageDevAid is the Slice-4 development aid - NOT a stable
// surface. Opens a temp SQLite event log under
// $TMPDIR/carlos-manage-devaid/state.db, seeds ~8 sample agents
// covering most SPEC states plus a 3-level lineage, and drops into
// the manage TUI so the roster / focus pane / verbs can be exercised
// by hand.
//
// Pass a Supervisor=nil to the TUI so the verbs surface a "no
// supervisor wired" line in the status bar rather than fanning out
// to a real one. This is the smoke harness - not the product.
func runManageDevAid() error {
	// Dev-aid: no cfg on disk; use env-only autodetect.
	applyTheme(nil)
	dir := filepath.Join(os.TempDir(), "carlos-manage-devaid")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("dev-aid mkdir: %w", err)
	}
	dbPath := filepath.Join(dir, "state.db")
	log, err := agent.OpenSQLiteEventLog(dbPath)
	if err != nil {
		return fmt.Errorf("dev-aid open log: %w", err)
	}
	defer log.Close()

	if err := seedManageDevAid(log); err != nil {
		return fmt.Errorf("dev-aid seed: %w", err)
	}

	fmt.Fprintln(os.Stderr, "carlos: manage dev-aid - Slice 4 smoke harness, not a public surface.")
	fmt.Fprintf(os.Stderr, "carlos:   db = %s\n", dbPath)
	fmt.Fprintln(os.Stderr, "carlos:   ctrl-c to quit; verbs (s/i/x) surface 'not implemented' until Slice 3 verbs land.")

	src := manage.NewSQLiteSnapshotSource(log)
	m := manage.New(src, log, nil)
	if _, err := m.Run(); err != nil {
		return fmt.Errorf("dev-aid run: %w", err)
	}
	return nil
}

// seedManageDevAid writes a representative roster: top-level "review
// branch" parent with two children (one awaiting input, one running),
// plus a handful of siblings in distinct states so the badge palette
// and sort behavior are visible at first paint.
//
// Idempotent: if the agent table already has rows we skip the
// re-seed. State.db is durable across runs of the dev-aid; the
// developer can `rm -rf $TMPDIR/carlos-manage-devaid` to reset.
func seedManageDevAid(log *agent.SQLiteEventLog) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	existing, err := log.NonTerminalAgents(ctx)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}

	type seed struct {
		ID, ParentID, Title, Model string
		State                      agent.State
		TokensIn, TokensOut        int64
		CostCents                  int64
	}
	root := "01HVDEV0DEV0DEV0DEV0DEV001"
	childA := "01HVDEV0DEV0DEV0DEV0DEV002"
	childB := "01HVDEV0DEV0DEV0DEV0DEV003"
	grand := "01HVDEV0DEV0DEV0DEV0DEV004"
	seeds := []seed{
		{ID: root, Title: "review the open PR branch", Model: "claude-4.7-sonnet", State: agent.StateRunning, TokensIn: 12_400, TokensOut: 3_120, CostCents: 47},
		{ID: childA, ParentID: root, Title: "summarize commits since divergence", Model: "claude-4.7-haiku", State: agent.StateAwaitingInput, TokensIn: 4_120, TokensOut: 880, CostCents: 8},
		{ID: childB, ParentID: root, Title: "diff vendored deps", Model: "claude-4.7-haiku", State: agent.StateRunning, TokensIn: 6_200, TokensOut: 1_400, CostCents: 12},
		{ID: grand, ParentID: childB, Title: "fetch tarball + sha256 each", Model: "claude-4.7-haiku", State: agent.StateBlocked, TokensIn: 220, TokensOut: 40, CostCents: 1},
		{ID: "01HVDEV0DEV0DEV0DEV0DEV005", Title: "sweep stale skill proposals", Model: "claude-4.7-haiku", State: agent.StatePausedByUser, TokensIn: 1_900, TokensOut: 320, CostCents: 4},
		{ID: "01HVDEV0DEV0DEV0DEV0DEV006", Title: "draft the weekly digest", Model: "gpt-4o", State: agent.StateCompacting, TokensIn: 28_400, TokensOut: 9_200, CostCents: 142},
		{ID: "01HVDEV0DEV0DEV0DEV0DEV007", Title: "rebuild the embedding index", Model: "llama3.1:8b", State: agent.StateDone, TokensIn: 800, TokensOut: 200, CostCents: 0},
		{ID: "01HVDEV0DEV0DEV0DEV0DEV008", Title: "verify the changelog against tags", Model: "claude-4.7-haiku", State: agent.StateOrphaned, TokensIn: 320, TokensOut: 80, CostCents: 1},
	}

	for _, s := range seeds {
		rootID := s.ParentID
		if rootID == "" {
			rootID = s.ID
		}
		payload, err := agent.NewStateChangeCreated(agent.AgentCreated{
			ID: s.ID, ParentID: s.ParentID, RootID: rootID, Title: s.Title, Model: s.Model,
		})
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := log.Append(ctx, agent.Event{
			AgentID: s.ID, TS: now, Type: agent.EvtStateChange, Payload: payload,
		}); err != nil {
			return err
		}
		row := agent.AgentRow{
			ID: s.ID, ParentID: s.ParentID, RootID: rootID,
			State: s.State, Attempt: 1, Title: s.Title, Model: s.Model,
			TokensIn: s.TokensIn, TokensOut: s.TokensOut, CostCents: s.CostCents,
			CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
		}
		if err := log.InsertAgent(ctx, row); err != nil {
			return err
		}
		if s.State != agent.StateSpawning {
			if err := log.UpdateAgentState(ctx, s.ID, s.State, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// seedChatDevAid writes a `created` event so the projection has a row
// and the header badge has something to display. Side-loads a user
// message so the transcript isn't empty on first paint.
func seedChatDevAid(log *agent.SQLiteEventLog, agentID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	created, err := agent.NewStateChangeCreated(agent.AgentCreated{
		ID:     agentID,
		RootID: agentID,
		Title:  "chat dev-aid",
		Model:  "fake:smoke",
	})
	if err != nil {
		return err
	}
	if _, err := log.Append(ctx, agent.Event{
		AgentID: agentID,
		TS:      time.Now().UTC(),
		Type:    agent.EvtStateChange,
		Payload: created,
	}); err != nil {
		return err
	}
	return nil
}

type tuiRuntimeController struct {
	ctx            context.Context
	cfgStore       *config.Store
	rt             *runtime.Runtime
	sup            *agent.Supervisor
	parentReg      *tools.Registry
	layered        *agent.LayeredApprover
	mcpAvail       *mcpAvailability
	toolSelector   func([]providers.ToolSpec, string) []providers.ToolSpec
	log            *agent.SQLiteEventLog
	src            chatglue.TextSource
	defaultAgentID string
	cwd            string

	// Optional hook in tests to observe or fail loop startup with the
	// bound agentID.
	startLoop func(chatglue.Config, string) (*chatglue.Loop, error)

	// switchMu serializes resumeSession, swapFrame, and swapModel so a
	// concurrent swap cannot overwrite liveLoop with stale config or leak
	// an intermediate loop.
	switchMu        sync.Mutex
	loopMu          sync.Mutex
	liveLoop        *chatglue.Loop
	liveSystem      string
	activeFrameName string
}

func (c *tuiRuntimeController) liveFrameName() string {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	return c.activeFrameName
}

func (c *tuiRuntimeController) liveSystemPrompt() string {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	return c.liveSystem
}

func (c *tuiRuntimeController) liveAgentID() string {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	return c.defaultAgentID
}

func (c *tuiRuntimeController) getLiveLoop() *chatglue.Loop {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	return c.liveLoop
}

func (c *tuiRuntimeController) setLiveLoop(l *chatglue.Loop) {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	c.liveLoop = l
}

func (c *tuiRuntimeController) setResumedSession(agentID string, l *chatglue.Loop) {
	c.loopMu.Lock()
	defer c.loopMu.Unlock()
	c.defaultAgentID = agentID
	c.liveLoop = l
}

func (c *tuiRuntimeController) launchLoop(cfg chatglue.Config, agentID string) (*chatglue.Loop, error) {
	if c.startLoop != nil {
		return c.startLoop(cfg, agentID)
	}
	nl := chatglue.NewLoop(cfg, c.log, c.src, agentID)
	if err := nl.Start(c.ctx); err != nil {
		return nil, err
	}
	return nl, nil
}

func (c *tuiRuntimeController) resumeSession(picked string) (bool, error) {
	c.switchMu.Lock()
	defer c.switchMu.Unlock()

	oldAgentID := c.liveAgentID()
	curSystem := c.liveSystemPrompt()
	curProvName, curModel := c.rt.LiveIdentity()
	curProv := c.rt.LiveProvider()
	snap := c.cfgStore.Snapshot()
	loopCfg := chatglue.Config{
		Provider:   curProv,
		Model:      curModel,
		Tools:      c.parentReg,
		Approver:   c.layered,
		System:     curSystem,
		ToolSelect: c.toolSelector,
	}
	newLoop, createdNew, err := prepareResumedLoop(
		c.ctx, c.log, picked, curProvName, snap.UserName, loopCfg, c.launchLoop,
	)
	if err != nil {
		return createdNew, err
	}

	c.loopMu.Lock()
	old := c.liveLoop
	c.defaultAgentID = picked
	c.liveLoop = newLoop
	c.loopMu.Unlock()
	if old != nil {
		old.Stop()
	}
	if oldAgentID != "" && oldAgentID != picked {
		c.sup.StopHeartbeat(oldAgentID)
	}
	c.sup.StartHeartbeat(c.ctx, picked)
	return createdNew, nil
}

func (c *tuiRuntimeController) switchActive(name string) error {
	if err := c.swapFrame(name); err != nil {
		return err
	}
	if _, err := switchActiveFrameInStore(c.cfgStore, name); err != nil {
		return err
	}
	return nil
}

func (c *tuiRuntimeController) swapFrame(newFrameName string) error {
	c.switchMu.Lock()
	defer c.switchMu.Unlock()

	curCfg := c.cfgStore.Snapshot()
	res, err := c.rt.SwitchFrame(curCfg, newFrameName)
	if err != nil {
		return err
	}
	// Update approver frame subtrees, selector frame allowlist, and registry
	// BEFORE exposing the new frame to sup and starting newLoop.
	if c.layered != nil {
		if len(res.FrameSubtrees) > 0 {
			c.layered.SetFrameSubtrees(res.FrameName, res.FrameSubtrees)
		} else {
			c.layered.SetFrameSubtrees("", nil)
		}
	}
	if c.mcpAvail != nil {
		c.mcpAvail.setFrame(curCfg.MCP, res.FrameName)
	}
	if c.parentReg != nil {
		c.parentReg.Rebind(c.rt.RegistryConfig(curCfg, res.FrameName))
	}
	if c.sup != nil {
		c.sup.SetMode(frame.EffectiveMode(*res.ActiveFrame))
		c.sup.SetProvider(res.Dispatch.Provider)
		c.sup.SetBaseRegistry(res.BaseReg)
		c.sup.SetDefaultModel(res.Dispatch.Model)
	}

	agentID := c.liveAgentID()
	newLoop, err := c.launchLoop(chatglue.Config{
		Provider:   res.Dispatch.Provider,
		Model:      res.Dispatch.Model,
		Tools:      c.parentReg,
		Approver:   c.layered,
		System:     res.SystemPrompt,
		ToolSelect: c.toolSelector,
	}, agentID)
	if err != nil {
		return fmt.Errorf("start new loop: %w", err)
	}

	c.loopMu.Lock()
	old := c.liveLoop
	c.liveLoop = newLoop
	c.liveSystem = res.SystemPrompt
	c.activeFrameName = res.FrameName
	c.loopMu.Unlock()
	if old != nil {
		old.Stop()
	}
	return nil
}

func (c *tuiRuntimeController) swapModel(reqProvider, reqModel string) (string, string, error) {
	c.switchMu.Lock()
	defer c.switchMu.Unlock()

	curCfg := c.cfgStore.Snapshot()
	curFrameName := c.liveFrameName()
	var af *frame.Frame
	if curFrameName != "" {
		af = curCfg.Frames.Find(curFrameName)
	}
	if af == nil {
		af, _, _ = runtime.ResolveFrame(curCfg, runtime.FrameInput{
			Env: os.Getenv("CARLOS_FRAME"),
			Cwd: c.cwd,
		})
	}
	res, err := c.rt.SwitchModel(curCfg, reqProvider, reqModel, af)
	if err != nil {
		return "", "", err
	}
	if c.parentReg != nil {
		c.parentReg.Rebind(c.rt.RegistryConfig(curCfg, res.FrameName))
	}
	if c.sup != nil {
		c.sup.SetProvider(res.Dispatch.Provider)
		c.sup.SetDefaultModel(res.Dispatch.Model)
	}

	agentID := c.liveAgentID()
	newLoop, err := c.launchLoop(chatglue.Config{
		Provider:   res.Dispatch.Provider,
		Model:      res.Dispatch.Model,
		Tools:      c.parentReg,
		Approver:   c.layered,
		System:     res.SystemPrompt,
		ToolSelect: c.toolSelector,
	}, agentID)
	if err != nil {
		return "", "", fmt.Errorf("start new loop: %w", err)
	}

	c.loopMu.Lock()
	old := c.liveLoop
	c.liveLoop = newLoop
	c.liveSystem = res.SystemPrompt
	c.loopMu.Unlock()
	if old != nil {
		old.Stop()
	}
	_ = c.log.UpdateAgentModel(c.ctx, agentID, res.Dispatch.Model)
	_, _ = persistModelChoiceInStore(c.cfgStore, res.Dispatch.Name, res.Dispatch.Model)
	return res.Dispatch.Name, res.Dispatch.Model, nil
}
