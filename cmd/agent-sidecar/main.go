package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/leowzz/agent-sidecar/internal/config"
	"github.com/leowzz/agent-sidecar/internal/ipc"
	"github.com/leowzz/agent-sidecar/internal/lsclient"
	"github.com/leowzz/agent-sidecar/internal/model"
	"github.com/leowzz/agent-sidecar/internal/store"
	"github.com/leowzz/agent-sidecar/internal/tui"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "hook":
		runHook(os.Args[2:])
	case "serve":
		runServe(os.Args[2:])
	case "tui":
		runTUI(os.Args[2:])
	case "probe":
		runProbe(os.Args[2:])
	default:
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `agent-sidecar - Compliant 3-state session monitor & mouse TUI for Antigravity App

Usage:
  agent-sidecar hook --event <SessionStart|PreInvocation|PreToolUse|PostToolUse|Stop>
  agent-sidecar serve [--data-dir <dir>]
  agent-sidecar tui [--demo] [--data-dir <dir>]
  agent-sidecar probe [--data-dir <dir>]
`)
}

// runHook is invoked by Antigravity hooks.json. It MUST be fast, never block, and always exit 0.
func runHook(args []string) {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	event := fs.String("event", "", "hook event name")
	dataDir := fs.String("data-dir", "", "state directory")
	_ = fs.Parse(args)

	raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 2*1024*1024))
	var payload struct {
		ConversationID    string   `json:"conversationId"`
		WorkspacePaths    []string `json:"workspacePaths"`
		TranscriptPath    string   `json:"transcriptPath"`
		ModelName         string   `json:"modelName"`
		TerminationReason string   `json:"terminationReason"`
		ToolCall          struct {
			Name string `json:"name"`
		} `json:"toolCall"`
		ToolName string `json:"toolName"`
	}
	_ = json.Unmarshal(raw, &payload)

	if payload.ConversationID != "" {
		st := store.New(*dataDir)
		prev, _ := st.LoadHookState(payload.ConversationID)
		if prev == nil {
			prev = &model.HookState{ConversationID: payload.ConversationID}
		}
		now := time.Now()
		prev.LastEvent = *event
		prev.UpdatedAt = now
		if len(payload.WorkspacePaths) > 0 && payload.WorkspacePaths[0] != "" {
			prev.WorkspacePath = payload.WorkspacePaths[0]
		}
		if payload.TranscriptPath != "" {
			prev.TranscriptPath = payload.TranscriptPath
			if strings.Contains(payload.TranscriptPath, "antigravity-cli") {
				prev.Source = "cli"
			} else {
				prev.Source = "app"
			}
		}
		if payload.ModelName != "" {
			prev.ModelName = payload.ModelName
		}

		toolName := payload.ToolCall.Name
		if toolName == "" {
			toolName = payload.ToolName
		}

		switch *event {
		case "SessionStart", "PreInvocation":
			prev.PendingTool = ""
			prev.PendingToolSince = time.Time{}
			prev.TerminationReason = ""
			prev.Unread = false
		case "PreToolUse":
			prev.PendingTool = toolName
			prev.PendingToolSince = now
			prev.TerminationReason = ""
			prev.Unread = false
		case "PostToolUse":
			prev.PendingTool = ""
			prev.PendingToolSince = time.Time{}
			prev.Unread = false
		case "Stop":
			prev.PendingTool = ""
			prev.PendingToolSince = time.Time{}
			prev.TerminationReason = payload.TerminationReason
			prev.Unread = true
		}
		_ = st.SaveHookState(prev)
	}

	// Preserve Antigravity built-in permission gates:
	// - PreToolUse: empty stdout + exit 0 (never emit {"decision":"allow"})
	// - PostToolUse: "{}" + exit 0
	if *event == "PostToolUse" {
		fmt.Println("{}")
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "state directory")
	cfgPath := fs.String("config", "", "path to config.yaml")
	_ = fs.Parse(args)

	cfg := config.Load(*cfgPath)
	st := store.New(*dataDir)
	ls := lsclient.FromEnv()
	srv := ipc.NewServerWithConfig(st, ls, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := srv.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "serve error: %v\n", err)
		os.Exit(1)
	}
}

func runTUI(args []string) {
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	demo := fs.Bool("demo", false, "run with demo 3-state sessions")
	noAutoJump := fs.Bool("no-auto-jump", false, "copy title & activate Antigravity without auto Cmd+K keystrokes")
	dataDir := fs.String("data-dir", "", "state directory")
	_ = fs.Parse(args)

	if err := tui.Run(tui.Options{
		Demo:     *demo,
		AutoJump: !*noAutoJump,
		Store:    store.New(*dataDir),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "tui error: %v\n", err)
		os.Exit(1)
	}
}

func runProbe(args []string) {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "state directory")
	_ = fs.Parse(args)

	st := store.New(*dataDir)
	fmt.Println("=== agent-sidecar Feasibility Probe ===")
	fmt.Printf("DataDir:    %s\n", st.DataDir)
	fmt.Printf("SocketPath: %s\n\n", st.SocketPath())

	// 1. Direct ConversationService check (redacted)
	ls := lsclient.FromEnv()
	fmt.Printf("[1] Direct ConversationService (from current shell)\n")
	if !ls.Configured() {
		fmt.Println("    status: NOT CONFIGURED in this shell (expected outside Antigravity agent shell)")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		convs, err := ls.ListConversations(ctx, 20, false)
		cancel()
		if err != nil {
			fmt.Printf("    status: ERROR (%v)\n", err)
		} else {
			counts := map[string]int{}
			for _, c := range convs {
				counts[c.State.RunState]++
			}
			fmt.Printf("    status: OK (%d active conversations, runStates=%v)\n", len(convs), counts)
		}
	}

	// 2. Sidecar Unix Socket & probe.json check
	fmt.Printf("\n[2] Sidecar Bridge Socket & Inherited Env Probe\n")
	client := ipc.NewClient(st.SocketPath())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	health, err := client.Health(ctx)
	cancel()
	if err == nil && health != nil {
		fmt.Printf("    socket: LIVE (pid=%d, lsReachable=%v, count=%d)\n", health.PID, health.HasLSAddress && health.LSReachable, health.LSConversationCount)
		fmt.Printf("    envNames: %v\n", health.AntigravityEnvNames)
	} else if saved, serr := st.LoadProbe(); serr == nil && saved != nil {
		fmt.Printf("    socket: OFFLINE (last probe at %s, pid=%d, hasLS=%v, hasCSRF=%v, lsReachable=%v)\n",
			saved.UpdatedAt.Format(time.RFC3339), saved.PID, saved.HasLSAddress, saved.HasCSRFToken, saved.LSReachable)
		fmt.Printf("    lastEnvNames: %v\n", saved.AntigravityEnvNames)
	} else {
		fmt.Println("    socket: NOT RUNNING (run `make install-plugin` or `make serve` to test)")
	}

	// 3. Offline local brain transcripts check
	fmt.Printf("\n[3] Local Brain Transcripts (Read-Only Fallback)\n")
	offline, err := st.ScanLocalBrainSessions(10)
	if err != nil {
		fmt.Printf("    status: ERROR (%v)\n", err)
	} else {
		previewOK := 0
		for _, s := range offline.Sessions {
			if msgs, perr := store.ReadTranscriptPreview(s.TranscriptPath, 4); perr == nil && len(msgs) > 0 {
				previewOK++
			}
		}
		fmt.Printf("    status: OK (found %d recent transcripts, %d previewable)\n", len(offline.Sessions), previewOK)
	}

	// 4. End-to-end 3-state derivation self-check
	fmt.Printf("\n[4] 3-State Machine Self-Check\n")
	now := time.Now()
	b1, l1, _, _ := model.DeriveBucket("RUN_STATE_RUNNING", &model.HookState{LastEvent: "PreToolUse", PendingTool: "ask_question", PendingToolSince: now}, now, 5*time.Second)
	b2, l2, _, _ := model.DeriveBucket("RUN_STATE_RUNNING", &model.HookState{LastEvent: "PreInvocation", UpdatedAt: now}, now, 5*time.Second)
	b3, l3, _, _ := model.DeriveBucket("RUN_STATE_IDLE", &model.HookState{LastEvent: "Stop", TerminationReason: "model_stop", Unread: true, UpdatedAt: now}, now, 5*time.Second)
	fmt.Printf("    ask_question -> %s (%s)\n", b1, l1)
	fmt.Printf("    PreInvocation -> %s (%s)\n", b2, l2)
	fmt.Printf("    Stop(normal) -> %s (%s)\n", b3, l3)

	// 5. Summary config & cache status (never print secret values)
	cfg := config.Load("")
	titles, _ := st.LoadTitles()
	fmt.Printf("\n[5] Summary Config (config.yaml + .env)\n")
	fmt.Printf("    configPath: %s (envLoaded=%v)\n", cfg.ConfigPath, cfg.EnvLoaded)
	fmt.Printf("    enabled=%v model=%s baseURL=%s apiKeyConfigured=%v cachedTitles=%d\n",
		cfg.Summary.Enabled, cfg.Summary.Model, cfg.Summary.BaseURL, cfg.APIKey() != "", len(titles))
}
