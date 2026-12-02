package ipc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leowzz/agent-sidecar/internal/config"
	"github.com/leowzz/agent-sidecar/internal/lsclient"
	"github.com/leowzz/agent-sidecar/internal/model"
	"github.com/leowzz/agent-sidecar/internal/store"
	"github.com/leowzz/agent-sidecar/internal/summarizer"
	"github.com/leowzz/agent-sidecar/internal/webui"
)

const DefaultStandaloneAddr = "127.0.0.1:47891"

// Server runs inside the Antigravity Sidecar process and exposes:
// 1. A 0600 Unix Domain Socket API (for the terminal TUI),
// 2. A loopback HTTP Web UI on ANTIGRAVITY_SIDECAR_WEB_PORT (for Antigravity App Aux Pane), and
// 3. A fixed loopback HTTP Web UI on StandaloneAddr (default 127.0.0.1:47891) for the native macOS sidebar window.
type Server struct {
	Store          *store.Store
	LS             *lsclient.Client
	Cfg            *config.Config
	Summarizer     *summarizer.Summarizer
	PollRate       time.Duration
	WebPort        string
	UIToken        string
	StandaloneAddr string

	mu           sync.RWMutex
	snapshot     *model.Snapshot
	probe        *model.ProbeReport
	prevRunState map[string]string
	workingSince map[string]time.Time
	lastSnapHash string

	sseMu   sync.Mutex
	sseSubs map[chan []byte]struct{}
}

func NewServer(st *store.Store, ls *lsclient.Client) *Server {
	return NewServerWithConfig(st, ls, config.Load(""))
}

func NewServerWithConfig(st *store.Store, ls *lsclient.Client, cfg *config.Config) *Server {
	if cfg == nil {
		cfg = config.Default()
	}
	standalone := strings.TrimSpace(os.Getenv("AGENT_SIDECAR_STANDALONE_ADDR"))
	if standalone == "" {
		standalone = strings.TrimSpace(cfg.StandaloneAddr)
	}
	if standalone == "" {
		standalone = DefaultStandaloneAddr
	}
	if strings.EqualFold(standalone, "off") || strings.EqualFold(standalone, "none") {
		standalone = ""
	}
	return &Server{
		Store:          st,
		LS:             ls,
		Cfg:            cfg,
		Summarizer:     summarizer.New(cfg, st.SummaryLogPath()),
		PollRate:       2 * time.Second,
		WebPort:        strings.TrimSpace(os.Getenv("ANTIGRAVITY_SIDECAR_WEB_PORT")),
		UIToken:        strings.TrimSpace(os.Getenv("ANTIGRAVITY_SIDECAR_UI_TOKEN")),
		StandaloneAddr: standalone,
		probe:          buildProbeReport(st.SocketPath(), ls),
		prevRunState:   map[string]string{},
		workingSince:   map[string]time.Time{},
		sseSubs:        map[chan []byte]struct{}{},
	}
}

func (s *Server) Run(ctx context.Context) error {
	if err := s.Store.EnsureDirs(); err != nil {
		return err
	}
	sockPath := s.Store.SocketPath()
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		ln.Close()
		return fmt.Errorf("chmod socket: %w", err)
	}
	defer func() {
		ln.Close()
		_ = os.Remove(sockPath)
	}()

	s.probe = buildProbeReport(sockPath, s.LS)
	s.refreshOnce(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", s.handleHealth)
	mux.HandleFunc("/v1/snapshot", s.handleSnapshot)
	mux.HandleFunc("/v1/preview", s.handlePreview)
	mux.HandleFunc("/v1/update", s.handleUpdate)
	mux.HandleFunc("/v1/read", s.handleRead)
	mux.HandleFunc("/v1/settle", s.handleSettle(true))
	mux.HandleFunc("/v1/unsettle", s.handleSettle(false))
	mux.HandleFunc("/v1/resummarize", s.handleResummarize)

	httpSrv := &http.Server{Handler: mux}

	var webSrv *http.Server
	if s.WebPort != "" {
		webSrv = &http.Server{
			Addr:    "127.0.0.1:" + s.WebPort,
			Handler: s.WebHandler(),
		}
		go func() {
			if webErr := webSrv.ListenAndServe(); webErr != nil && !errors.Is(webErr, http.ErrServerClosed) {
				fmt.Fprintf(os.Stderr, "[agent-sidecar] web ui server error: %v\n", webErr)
			}
		}()
	}

	var standaloneSrv *http.Server
	if s.StandaloneAddr != "" {
		standaloneSrv = &http.Server{
			Addr:    s.StandaloneAddr,
			Handler: s.StandaloneHandler(),
		}
		go func() {
			if err := standaloneSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintf(os.Stderr, "[agent-sidecar] standalone web ui (%s) error: %v\n", s.StandaloneAddr, err)
			}
		}()
	}

	go func() {
		ticker := time.NewTicker(s.PollRate)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = httpSrv.Shutdown(shutdownCtx)
				if webSrv != nil {
					_ = webSrv.Shutdown(shutdownCtx)
				}
				if standaloneSrv != nil {
					_ = standaloneSrv.Shutdown(shutdownCtx)
				}
				cancel()
				return
			case <-ticker.C:
				s.refreshOnce(ctx)
			}
		}
	}()

	err = httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// WebHandler builds the loopback HTTP handler embedded inside Antigravity App's sidecar pane (token-gated).
func (s *Server) WebHandler() http.Handler {
	return s.buildWebHandler(true)
}

// StandaloneHandler builds the fixed loopback HTTP handler for the external native macOS window (same-origin guarded).
func (s *Server) StandaloneHandler() http.Handler {
	return s.buildWebHandler(false)
}

func (s *Server) buildWebHandler(requireToken bool) http.Handler {
	guard := s.requireSameOriginLoopback
	if requireToken {
		guard = s.requireUIToken
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(webui.LoadIndexHTML())
	})
	mux.HandleFunc("/preload.js", func(w http.ResponseWriter, r *http.Request) {
		data, _ := webui.LoadPreloadJS()
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/api/snapshot", s.handleSnapshot)
	mux.HandleFunc("/api/events", s.handleSSE)
	mux.HandleFunc("/api/ui-version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"version": webui.UIVersion()})
	})
	mux.HandleFunc("/api/settle", guard(s.handleSettle(true)))
	mux.HandleFunc("/api/unsettle", guard(s.handleSettle(false)))
	mux.HandleFunc("/api/read", guard(s.handleRead))
	mux.HandleFunc("/api/update", guard(s.handleUpdate))
	mux.HandleFunc("/api/open", guard(s.handleOpenInApp))
	mux.HandleFunc("/api/resummarize", guard(s.handleResummarize))
	return mux
}

func (s *Server) requireSameOriginLoopback(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin != "" && !isLoopbackOrigin(origin) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden origin"})
				return
			}
		}
		next(w, r)
	}
}

func isLoopbackOrigin(origin string) bool {
	return strings.HasPrefix(origin, "http://127.0.0.1:") ||
		origin == "http://127.0.0.1" ||
		strings.HasPrefix(origin, "http://localhost:") ||
		origin == "http://localhost"
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan []byte, 4)
	s.sseMu.Lock()
	s.sseSubs[ch] = struct{}{}
	s.sseMu.Unlock()
	defer func() {
		s.sseMu.Lock()
		delete(s.sseSubs, ch)
		s.sseMu.Unlock()
	}()

	// Send initial snapshot immediately.
	s.mu.RLock()
	initial := s.snapshot
	s.mu.RUnlock()
	if initial != nil {
		if b, err := json.Marshal(initial); err == nil {
			fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b)
			flusher.Flush()
		}
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case payload := <-ch:
			fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", payload)
			flusher.Flush()
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) broadcastSnapshot(snap *model.Snapshot) {
	if snap == nil {
		return
	}
	// Hash sessions only (excluding GeneratedAt) so idle polls emit zero SSE traffic.
	sessionsJSON, err := json.Marshal(snap.Sessions)
	if err != nil {
		return
	}
	sum := sha256.Sum256(sessionsJSON)
	hash := hex.EncodeToString(sum[:8])

	s.mu.Lock()
	changed := hash != s.lastSnapHash
	if changed {
		s.lastSnapHash = hash
	}
	s.mu.Unlock()
	if !changed {
		return
	}

	payload, err := json.Marshal(snap)
	if err != nil {
		return
	}
	s.sseMu.Lock()
	for ch := range s.sseSubs {
		select {
		case ch <- payload:
		default:
			// Drop if slow consumer; next change will catch it up.
		}
	}
	s.sseMu.Unlock()
}

func (s *Server) handleOpenInApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(req.Title)
	if runtime.GOOS != "darwin" || title == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "noop"})
		return
	}

	pb := exec.Command("pbcopy")
	pb.Stdin = strings.NewReader(title)
	_ = pb.Run()

	// Hardware key codes avoid Chinese IME interference:
	// Activate Antigravity -> Cmd+K (40) -> Cmd+A (0) -> Cmd+V (9) -> Return (36).
	script := `
tell application "Antigravity" to activate
delay 0.16
tell application "System Events"
	tell process "Antigravity"
		key code 40 using {command down}
		delay 0.20
		key code 0 using {command down}
		key code 9 using {command down}
		delay 0.26
		key code 36
	end tell
end tell
`
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	if err != nil {
		_ = exec.Command("open", "-a", "Antigravity").Start()
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not allowed") || strings.Contains(msg, "1002") || strings.Contains(msg, "assistive") {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"mode":    "manual",
				"message": "已切到 Antigravity 并复制标题（给 Antigravity/侧栏开辅助功能权限后可全自动跳转，或直接 Cmd+K → Cmd+V）",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"mode":    "manual",
			"message": "已切到 Antigravity 并复制标题，请 Cmd+K 粘贴",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "auto"})
}

func (s *Server) scheduleAutoSummaries(sessions []model.Session) {
	if s.Summarizer == nil || !s.Summarizer.Enabled() {
		return
	}
	scfg := s.Summarizer.Config()
	for _, sess := range sessions {
		if sess.Settled || sess.DisplayTitle != "" {
			continue
		}
		if !s.Summarizer.ShouldAutoSummarize(sess.Title) {
			continue
		}
		tp := sess.TranscriptPath
		if tp == "" {
			tp = store.DefaultTranscriptPath(sess.ID)
		}
		userMsgs := store.ExtractFirstUserMessages(tp, scfg.MaxUserMessages, scfg.MaxCharsPerMessage)
		if sess.Title == "" && len(userMsgs) == 0 {
			continue
		}
		rawTitle := sess.Title
		req := summarizer.Request{
			ConversationID: sess.ID,
			RepoName:       sess.RepoName,
			RawTitle:       rawTitle,
			UserMessages:   userMsgs,
		}
		s.Summarizer.EnqueueAsync(req, func(convID, title string) {
			s.applyAndBroadcastSummary(convID, title, rawTitle, scfg.Model)
		})
	}
}

func (s *Server) applyAndBroadcastSummary(convID, displayTitle, rawTitle, modelName string) {
	_ = s.Store.SaveTitle(convID, store.TitleCacheEntry{
		DisplayTitle: displayTitle,
		SourceTitle:  rawTitle,
		Model:        modelName,
		UpdatedAt:    time.Now(),
	})

	s.mu.Lock()
	var snapCopy *model.Snapshot
	if s.snapshot != nil {
		for i := range s.snapshot.Sessions {
			if s.snapshot.Sessions[i].ID == convID {
				s.snapshot.Sessions[i].DisplayTitle = displayTitle
				break
			}
		}
		cp := *s.snapshot
		cp.Sessions = append([]model.Session(nil), s.snapshot.Sessions...)
		snapCopy = &cp
	}
	s.mu.Unlock()

	if snapCopy != nil {
		_ = s.Store.SaveSnapshot(snapCopy)
		s.broadcastSnapshot(snapCopy)
	}
}

func (s *Server) handleResummarize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Summarizer == nil || !s.Summarizer.Enabled() {
		http.Error(w, "摘要功能未启用或缺少 DEEPSEEK_API_KEY", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		ConversationID string `json:"conversationId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ConversationID == "" {
		http.Error(w, "invalid conversationId", http.StatusBadRequest)
		return
	}

	var target *model.Session
	s.mu.RLock()
	if s.snapshot != nil {
		for i := range s.snapshot.Sessions {
			if s.snapshot.Sessions[i].ID == req.ConversationID {
				cp := s.snapshot.Sessions[i]
				target = &cp
				break
			}
		}
	}
	s.mu.RUnlock()

	repoName := ""
	rawTitle := ""
	tp := store.DefaultTranscriptPath(req.ConversationID)
	if target != nil {
		repoName = target.RepoName
		rawTitle = target.Title
		if target.TranscriptPath != "" {
			tp = target.TranscriptPath
		}
	}
	scfg := s.Summarizer.Config()
	userMsgs := store.ExtractFirstUserMessages(tp, scfg.MaxUserMessages, scfg.MaxCharsPerMessage)

	sumCtx, cancel := context.WithTimeout(r.Context(), time.Duration(scfg.TimeoutSeconds)*time.Second)
	defer cancel()
	displayTitle, err := s.Summarizer.Summarize(sumCtx, summarizer.Request{
		ConversationID: req.ConversationID,
		RepoName:       repoName,
		RawTitle:       rawTitle,
		UserMessages:   userMsgs,
		Force:          true,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.applyAndBroadcastSummary(req.ConversationID, displayTitle, rawTitle, scfg.Model)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"displayTitle": displayTitle,
	})
}

func (s *Server) handleSettle(settled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ConversationID string `json:"conversationId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ConversationID == "" {
			http.Error(w, "invalid conversationId", http.StatusBadRequest)
			return
		}
		if settled {
			_ = s.Store.MarkRead(req.ConversationID)
		}
		if err := s.Store.SetSettled(req.ConversationID, settled); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.refreshOnce(r.Context())
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "settled": settled})
	}
}

func (s *Server) requireUIToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && s.UIToken != "" {
			provided := r.Header.Get("X-Sidecar-Token")
			if provided == "" {
				provided = r.URL.Query().Get("token")
			}
			if provided != s.UIToken {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) refreshOnce(ctx context.Context) {
	now := time.Now()
	hooks, _ := s.Store.LoadAllHookStates()

	var snap *model.Snapshot
	if s.LS != nil && s.LS.Configured() {
		remote, err := s.LS.ListConversations(ctx, 50, false)
		s.mu.Lock()
		s.probe.UpdatedAt = now
		if err != nil {
			s.probe.LSReachable = false
			s.probe.LSError = err.Error()
		} else {
			s.probe.LSReachable = true
			s.probe.LSConversationCount = len(remote)
			s.probe.LSError = ""
		}
		probeCopy := *s.probe
		s.mu.Unlock()
		_ = s.Store.SaveProbe(&probeCopy)

		if err == nil {
			// Detect active runs (clear stale unread) and true completions (RUNNING -> IDLE with no pending bg task).
			s.mu.Lock()
			for _, rc := range remote {
				prev := s.prevRunState[rc.ID]
				cur := rc.State.RunState
				tp := store.DefaultTranscriptPath(rc.ID)
				bgRunning, bgSince := store.HasPendingBackgroundWork(tp, now)

				if cur == "RUN_STATE_RUNNING" || cur == "RUN_STATE_CANCELLING" || bgRunning {
					if _, exists := s.workingSince[rc.ID]; !exists {
						if bgRunning && !bgSince.IsZero() {
							s.workingSince[rc.ID] = bgSince
						} else {
							s.workingSince[rc.ID] = now
						}
					}
					// Clear stale unread whenever a session resumes working (e.g., user sent a follow-up in native sidebar).
					_ = s.Store.MarkRead(rc.ID)
				} else {
					delete(s.workingSince, rc.ID)
					if prev == "RUN_STATE_RUNNING" || prev == "RUN_STATE_CANCELLING" || prev == "BG_RUNNING" {
						_ = s.Store.MarkUnread(rc.ID)
					}
				}
				if bgRunning && cur == "RUN_STATE_IDLE" {
					s.prevRunState[rc.ID] = "BG_RUNNING"
				} else {
					s.prevRunState[rc.ID] = cur
				}
			}
			workingCopy := make(map[string]time.Time, len(s.workingSince))
			for k, v := range s.workingSince {
				workingCopy[k] = v
			}
			s.mu.Unlock()

			hooks, _ = s.Store.LoadAllHookStates()
			sessions := model.Reconcile(remote, hooks, now, model.DefaultApprovalHeuristicThreshold)
			for i := range sessions {
				if sessions[i].TranscriptPath == "" {
					sessions[i].TranscriptPath = store.DefaultTranscriptPath(sessions[i].ID)
				}
				if sessions[i].Bucket == model.BucketIdle {
					if bgRunning, bgSince := store.HasPendingBackgroundWork(sessions[i].TranscriptPath, now); bgRunning {
						sessions[i].Bucket = model.BucketWorking
						sessions[i].StatusLabel = "后台运行中"
						sessions[i].Unread = false
						if !bgSince.IsZero() {
							sessions[i].StateSince = bgSince
						}
					}
				}
				if sessions[i].Bucket == model.BucketWorking {
					sessions[i].Unread = false
					if ws, ok := workingCopy[sessions[i].ID]; ok && sessions[i].StateSince.IsZero() {
						sessions[i].StateSince = ws
					}
				}
			}
			store.EnrichRepoNames(sessions)
			s.Store.ApplySettled(sessions)
			s.Store.ApplyTitles(sessions)
			model.SortSessions(sessions)
			s.scheduleAutoSummaries(sessions)
			snap = &model.Snapshot{
				GeneratedAt: now,
				DataSource:  "sidecar",
				Writable:    true,
				Sessions:    sessions,
			}
		}
	} else {
		s.mu.Lock()
		s.probe.UpdatedAt = now
		s.probe.LSReachable = false
		s.probe.LSError = "LS env vars not present in sidecar process"
		probeCopy := *s.probe
		s.mu.Unlock()
		_ = s.Store.SaveProbe(&probeCopy)
	}

	if snap == nil {
		fallback, _ := s.Store.ScanLocalBrainSessions(40)
		if fallback != nil {
			store.EnrichRepoNames(fallback.Sessions)
			s.Store.ApplySettled(fallback.Sessions)
			s.Store.ApplyTitles(fallback.Sessions)
			s.scheduleAutoSummaries(fallback.Sessions)
			fallback.DataSource = "sidecar-offline"
			snap = fallback
		}
	}

	if snap != nil {
		s.mu.Lock()
		s.snapshot = snap
		s.mu.Unlock()
		_ = s.Store.SaveSnapshot(snap)
		s.broadcastSnapshot(snap)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	p := s.probe
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("refresh") == "1" {
		s.refreshOnce(r.Context())
	}
	s.mu.RLock()
	snap := s.snapshot
	s.mu.RUnlock()
	if snap == nil {
		snap = &model.Snapshot{GeneratedAt: time.Now(), DataSource: "sidecar"}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	tp := store.DefaultTranscriptPath(id)
	if hk, err := s.Store.LoadHookState(id); err == nil && hk.TranscriptPath != "" {
		tp = hk.TranscriptPath
	}
	msgs, err := store.ReadTranscriptPreview(tp, 10)
	if err != nil {
		writeJSON(w, http.StatusOK, []model.PreviewMessage{})
		return
	}
	writeJSON(w, http.StatusOK, msgs)
}

type UpdateRequest struct {
	ConversationID string         `json:"conversationId"`
	Annotations    map[string]any `json:"annotations"`
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.LS == nil || !s.LS.Configured() {
		http.Error(w, "LS client not configured in sidecar", http.StatusServiceUnavailable)
		return
	}
	var req UpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if err := s.LS.UpdateAnnotations(r.Context(), req.ConversationID, req.Annotations); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.refreshOnce(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ConversationID string `json:"conversationId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	_ = s.Store.MarkRead(req.ConversationID)
	s.refreshOnce(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Client talks to the local sidecar over its 0600 Unix Domain Socket.
type Client struct {
	SocketPath string
	httpClient *http.Client
}

func NewClient(socketPath string) *Client {
	return &Client{
		SocketPath: socketPath,
		httpClient: &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

func (c *Client) Health(ctx context.Context) (*model.ProbeReport, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/v1/health", nil)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out model.ProbeReport
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Snapshot(ctx context.Context, refresh bool) (*model.Snapshot, error) {
	u := "http://unix/v1/snapshot"
	if refresh {
		u += "?refresh=1"
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("snapshot HTTP %d", resp.StatusCode)
	}
	var out model.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Update(ctx context.Context, convID string, annotations map[string]any) error {
	body, _ := json.Marshal(UpdateRequest{ConversationID: convID, Annotations: annotations})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/update", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("update HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) MarkRead(ctx context.Context, convID string) error {
	body, _ := json.Marshal(map[string]string{"conversationId": convID})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/read", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func (c *Client) SetSettled(ctx context.Context, convID string, settled bool) error {
	path := "http://unix/v1/settle"
	if !settled {
		path = "http://unix/v1/unsettle"
	}
	body, _ := json.Marshal(map[string]string{"conversationId": convID})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("settle HTTP %d", resp.StatusCode)
	}
	return nil
}

func buildProbeReport(sockPath string, ls *lsclient.Client) *model.ProbeReport {
	var names []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "ANTIGRAVITY_") || strings.HasPrefix(k, "AGENT_SIDECAR_") {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	now := time.Now()
	return &model.ProbeReport{
		PID:                 os.Getpid(),
		StartedAt:           now,
		UpdatedAt:           now,
		AntigravityEnvNames: names,
		HasLSAddress:        os.Getenv("ANTIGRAVITY_LS_ADDRESS") != "",
		HasCSRFToken:        os.Getenv("ANTIGRAVITY_CSRF_TOKEN") != "",
		HasAgentAPIExe:      os.Getenv("ANTIGRAVITY_AGENTAPI_EXE") != "",
		HasDataDir:          os.Getenv("ANTIGRAVITY_EXECUTABLE_DATA_DIR") != "",
		SocketPath:          filepath.Clean(sockPath),
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
