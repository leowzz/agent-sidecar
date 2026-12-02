package model

import (
	"testing"
	"time"
)

func TestDeriveBucket(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		runState   string
		hook       *HookState
		wantBucket Bucket
		wantKind   string
	}{
		{
			name:     "ask_question is always needs_attention even when remote says running",
			runState: "RUN_STATE_RUNNING",
			hook: &HookState{
				LastEvent:        "PreToolUse",
				PendingTool:      "ask_question",
				PendingToolSince: now.Add(-1 * time.Second),
				UpdatedAt:        now.Add(-1 * time.Second),
			},
			wantBucket: BucketNeedsAttention,
			wantKind:   "question",
		},
		{
			name:     "run_command under threshold stays working",
			runState: "RUN_STATE_RUNNING",
			hook: &HookState{
				LastEvent:        "PreToolUse",
				PendingTool:      "run_command",
				PendingToolSince: now.Add(-2 * time.Second),
				UpdatedAt:        now.Add(-2 * time.Second),
			},
			wantBucket: BucketWorking,
		},
		{
			name:     "long-running run_command stays working instead of false needs_attention",
			runState: "RUN_STATE_RUNNING",
			hook: &HookState{
				LastEvent:        "PreToolUse",
				PendingTool:      "run_command",
				PendingToolSince: now.Add(-15 * time.Second),
				UpdatedAt:        now.Add(-15 * time.Second),
			},
			wantBucket: BucketWorking,
		},
		{
			name:     "remote IDLE reconciles stale PreToolUse crash",
			runState: "RUN_STATE_IDLE",
			hook: &HookState{
				LastEvent:        "PreToolUse",
				PendingTool:      "run_command",
				PendingToolSince: now.Add(-30 * time.Second),
				UpdatedAt:        now.Add(-30 * time.Second),
			},
			wantBucket: BucketIdle,
		},
		{
			name:     "stop with error stays needs_attention",
			runState: "RUN_STATE_IDLE",
			hook: &HookState{
				LastEvent:         "Stop",
				TerminationReason: "error",
				UpdatedAt:         now.Add(-3 * time.Second),
			},
			wantBucket: BucketNeedsAttention,
			wantKind:   "error",
		},
		{
			name:       "remote running without hook is working",
			runState:   "RUN_STATE_RUNNING",
			hook:       nil,
			wantBucket: BucketWorking,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotBucket, _, gotKind, _ := DeriveBucket(tc.runState, tc.hook, now, 5*time.Second)
			if gotBucket != tc.wantBucket {
				t.Fatalf("bucket = %q, want %q", gotBucket, tc.wantBucket)
			}
			if gotKind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", gotKind, tc.wantKind)
			}
		})
	}
}

func TestReconcileExcludesHookOnlySubagentsWhenRemotePresent(t *testing.T) {
	now := time.Now()
	rc := RemoteConversation{ID: "main-1"}
	rc.State.RunState = "RUN_STATE_RUNNING"
	rc.Annotations.Title = "Main session"

	hooks := map[string]*HookState{
		"main-1": {ConversationID: "main-1", LastEvent: "Stop", Unread: true, UpdatedAt: now},
		"btw-99": {ConversationID: "btw-99", LastEvent: "Stop", Unread: true, UpdatedAt: now},
	}

	got := Reconcile([]RemoteConversation{rc}, hooks, now, DefaultApprovalHeuristicThreshold)
	if len(got) != 1 || got[0].ID != "main-1" {
		t.Fatalf("expected only top-level main-1, got %+v", got)
	}
	if got[0].Unread {
		t.Fatalf("expected running session main-1 to clear unread, got unread=true")
	}
}
