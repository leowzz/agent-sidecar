package model

import (
	"sort"
	"strings"
	"time"
)

// Bucket is the T3 Code-style 3-state session classification.
type Bucket string

const (
	BucketNeedsAttention Bucket = "needs_attention"
	BucketWorking        Bucket = "working"
	BucketIdle           Bucket = "idle"
)

// DefaultApprovalHeuristicThreshold marks potentially-gated tools as
// "possibly waiting for approval" if PreToolUse has not completed after this duration.
const DefaultApprovalHeuristicThreshold = 5 * time.Second

// HookState is the latest lifecycle signal observed from Antigravity Hooks for one conversation.
type HookState struct {
	ConversationID    string    `json:"conversationId"`
	WorkspacePath     string    `json:"workspacePath,omitempty"`
	TranscriptPath    string    `json:"transcriptPath,omitempty"`
	ModelName         string    `json:"modelName,omitempty"`
	LastEvent         string    `json:"lastEvent"`
	PendingTool       string    `json:"pendingTool,omitempty"`
	PendingToolSince  time.Time `json:"pendingToolSince,omitempty"`
	TerminationReason string    `json:"terminationReason,omitempty"`
	Unread            bool      `json:"unread,omitempty"`
	Source            string    `json:"source,omitempty"` // "app" | "cli"
	UpdatedAt         time.Time `json:"updatedAt"`
}

// RemoteConversation mirrors the subset of product.v1.ConversationService fields we use.
type RemoteConversation struct {
	ID          string `json:"id"`
	Metadata    struct {
		CreateTime           string   `json:"createTime"`
		ProjectID            string   `json:"projectId"`
		EnvironmentID        string   `json:"environmentId"`
		ParentConversationID string   `json:"parentConversationId"`
		RootConversationID   string   `json:"rootConversationId"`
		Tags                 []string `json:"tags"`
	} `json:"metadata"`
	Annotations struct {
		Title               string   `json:"title"`
		Tags                []string `json:"tags"`
		Archived            bool     `json:"archived"`
		Pinned              bool     `json:"pinned"`
		Starred             bool     `json:"starred"`
		ConversationGroupID string   `json:"conversationGroupId"`
	} `json:"annotations"`
	State struct {
		Summary    string `json:"summary"`
		RunState   string `json:"runState"`
		UpdateTime string `json:"updateTime"`
	} `json:"state"`
}

// Session is the unified projection rendered by the terminal TUI.
type Session struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	DisplayTitle   string    `json:"displayTitle,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	ProjectID      string    `json:"projectId,omitempty"`
	WorkspacePath  string    `json:"workspacePath,omitempty"`
	RepoName       string    `json:"repoName,omitempty"`
	TranscriptPath string    `json:"transcriptPath,omitempty"`
	ModelName      string    `json:"modelName,omitempty"`
	Source         string    `json:"source"` // "app" | "cli" | "demo"
	Bucket         Bucket    `json:"bucket"`
	StatusLabel    string    `json:"statusLabel"`
	AttentionKind  string    `json:"attentionKind,omitempty"` // "question" | "permission" | "error" | "approval_suspected"
	RunState       string    `json:"runState,omitempty"`
	PendingTool    string    `json:"pendingTool,omitempty"`
	Pinned         bool      `json:"pinned,omitempty"`
	Starred        bool      `json:"starred,omitempty"`
	Archived       bool      `json:"archived,omitempty"`
	Settled        bool      `json:"settled,omitempty"`
	SettledAt      time.Time `json:"settledAt,omitempty"`
	Unread         bool      `json:"unread,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt"`
	StateSince     time.Time `json:"stateSince,omitempty"`
}

// Snapshot is returned by the sidecar IPC and direct/offline loaders.
type Snapshot struct {
	GeneratedAt time.Time `json:"generatedAt"`
	DataSource  string    `json:"dataSource"` // "sidecar" | "direct-ls" | "offline" | "demo"
	Writable    bool      `json:"writable"`
	Sessions    []Session `json:"sessions"`
}

// ProbeReport records what official env vars and capabilities the sidecar observed (never secret values).
type ProbeReport struct {
	PID                 int       `json:"pid"`
	StartedAt           time.Time `json:"startedAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
	AntigravityEnvNames []string  `json:"antigravityEnvNames"`
	HasLSAddress        bool      `json:"hasLSAddress"`
	HasCSRFToken        bool      `json:"hasCSRFToken"`
	HasAgentAPIExe      bool      `json:"hasAgentAPIExe"`
	HasDataDir          bool      `json:"hasDataDir"`
	LSReachable         bool      `json:"lsReachable"`
	LSConversationCount int       `json:"lsConversationCount"`
	LSError             string    `json:"lsError,omitempty"`
	SocketPath          string    `json:"socketPath"`
}

// PreviewMessage is a lightweight user/assistant message extracted from transcript.jsonl.
type PreviewMessage struct {
	Role      string    `json:"role"` // "user" | "assistant"
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
	Model     string    `json:"model,omitempty"`
}

// DeriveBucket computes the 3-state bucket, human-readable label, and attention kind
// by reconciling authoritative ConversationService runState with live HookState signals.
func DeriveBucket(
	runState string,
	hook *HookState,
	now time.Time,
	approvalThreshold time.Duration,
) (bucket Bucket, label string, attentionKind string, stateSince time.Time) {
	if approvalThreshold <= 0 {
		approvalThreshold = DefaultApprovalHeuristicThreshold
	}

	remoteRunning := runState == "RUN_STATE_RUNNING" || runState == "RUN_STATE_CANCELLING"
	remoteIdle := runState == "RUN_STATE_IDLE"

	if hook != nil {
		// 1. Stop with error / max steps is always needs_attention until user looks or resumes.
		if hook.LastEvent == "Stop" && isAttentionTermination(hook.TerminationReason) && !remoteRunning {
			return BucketNeedsAttention, "异常终止: " + hook.TerminationReason, "error", hook.UpdatedAt
		}

		// 2. Authoritative remote IDLE overrides stale working/pending hook states (crash recovery).
		if remoteIdle {
			if hook.Unread {
				return BucketIdle, "刚完成", "", hook.UpdatedAt
			}
			return BucketIdle, "空闲", "", hook.UpdatedAt
		}

		// 3. Explicit interactive tools (ask_question / ask_permission) are 100% needs_attention.
		if hook.LastEvent == "PreToolUse" && hook.PendingTool != "" {
			tool := strings.ToLower(hook.PendingTool)
			since := hook.PendingToolSince
			if since.IsZero() {
				since = hook.UpdatedAt
			}
			switch {
			case tool == "ask_question":
				return BucketNeedsAttention, "等待回答", "question", since
			case tool == "ask_permission":
				return BucketNeedsAttention, "等待授权", "permission", since
			default:
				return BucketWorking, "执行工具: " + hook.PendingTool, "", since
			}
		}

		if hook.LastEvent == "PreInvocation" || hook.LastEvent == "SessionStart" || hook.LastEvent == "PostToolUse" {
			return BucketWorking, "思考/执行中", "", hook.UpdatedAt
		}
	}

	if remoteRunning {
		if runState == "RUN_STATE_CANCELLING" {
			return BucketWorking, "取消中", "", now
		}
		return BucketWorking, "运行中", "", now
	}

	if hook != nil && hook.Unread {
		return BucketIdle, "刚完成", "", hook.UpdatedAt
	}
	return BucketIdle, "空闲", "", time.Time{}
}

func isAttentionTermination(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	if r == "" || r == "model_stop" || r == "completed" || r == "user_cancelled" {
		return false
	}
	return strings.Contains(r, "error") || strings.Contains(r, "exceeded") || strings.Contains(r, "fail") || strings.Contains(r, "limit")
}

func isPotentiallyGatedTool(tool string) bool {
	switch tool {
	case "run_command", "write_file", "write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content":
		return true
	default:
		return strings.HasPrefix(tool, "mcp_")
	}
}

// Reconcile merges remote ConversationService items with local HookState items into sorted Sessions.
func Reconcile(
	remote []RemoteConversation,
	hooks map[string]*HookState,
	now time.Time,
	approvalThreshold time.Duration,
) []Session {
	seen := make(map[string]bool, len(remote))
	sessions := make([]Session, 0, len(remote)+len(hooks))

	for _, rc := range remote {
		if rc.Annotations.Archived {
			continue
		}
		seen[rc.ID] = true
		hk := hooks[rc.ID]
		bucket, label, kind, since := DeriveBucket(rc.State.RunState, hk, now, approvalThreshold)

		title := strings.TrimSpace(rc.Annotations.Title)
		if title == "" {
			title = strings.TrimSpace(rc.State.Summary)
		}
		if title == "" {
			title = shortID(rc.ID)
		}

		updatedAt := parseTime(rc.State.UpdateTime)
		if hk != nil && hk.UpdatedAt.After(updatedAt) {
			updatedAt = hk.UpdatedAt
		}
		if updatedAt.IsZero() {
			updatedAt = parseTime(rc.Metadata.CreateTime)
		}

		s := Session{
			ID:            rc.ID,
			Title:         title,
			Summary:       strings.TrimSpace(rc.State.Summary),
			ProjectID:     rc.Metadata.ProjectID,
			Source:        "app",
			Bucket:        bucket,
			StatusLabel:   label,
			AttentionKind: kind,
			RunState:      rc.State.RunState,
			Pinned:        rc.Annotations.Pinned,
			Starred:       rc.Annotations.Starred,
			Archived:      rc.Annotations.Archived,
			UpdatedAt:     updatedAt,
			StateSince:    since,
		}
		if hk != nil {
			s.WorkspacePath = hk.WorkspacePath
			s.TranscriptPath = hk.TranscriptPath
			s.ModelName = hk.ModelName
			s.PendingTool = hk.PendingTool
			if bucket != BucketWorking {
				s.Unread = hk.Unread
			}
			if hk.Source != "" {
				s.Source = hk.Source
			}
		}
		sessions = append(sessions, s)
	}

	// Only include hook-only sessions when remote list is unavailable (offline mode),
	// preventing subagents and /btw side chats from leaking into the main list.
	if len(remote) == 0 {
		for id, hk := range hooks {
			if seen[id] || hk == nil {
				continue
			}
			bucket, label, kind, since := DeriveBucket("", hk, now, approvalThreshold)
			src := hk.Source
			if src == "" {
				src = "app"
			}
			unread := hk.Unread
			if bucket == BucketWorking {
				unread = false
			}
			sessions = append(sessions, Session{
				ID:             id,
				Title:          shortID(id),
				WorkspacePath:  hk.WorkspacePath,
				TranscriptPath: hk.TranscriptPath,
				ModelName:      hk.ModelName,
				Source:         src,
				Bucket:         bucket,
				StatusLabel:    label,
				AttentionKind:  kind,
				PendingTool:    hk.PendingTool,
				Unread:         unread,
				UpdatedAt:      hk.UpdatedAt,
				StateSince:     since,
			})
		}
	}

	SortSessions(sessions)
	return sessions
}

// SortSessions orders sessions in T3 Code Inbox priority:
// 1. Pinned (recency)
// 2. Active (needs_attention -> unread completed -> read idle, each by recency)
// 3. Working (recency)
// 4. Settled (recency)
func SortSessions(sessions []Session) {
	rank := func(s Session) int {
		if s.Pinned {
			return 0
		}
		if s.Settled {
			return 5
		}
		switch s.Bucket {
		case BucketNeedsAttention:
			return 1
		case BucketIdle:
			if s.Unread {
				return 2
			}
			return 3
		case BucketWorking:
			return 4
		default:
			return 3
		}
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		ri, rj := rank(sessions[i]), rank(sessions[j])
		if ri != rj {
			return ri < rj
		}
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

func shortID(id string) string {
	if len(id) > 8 {
		return "session-" + id[:8]
	}
	if id == "" {
		return "unnamed-session"
	}
	return id
}
