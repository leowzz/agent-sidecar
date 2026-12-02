package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHasPendingBackgroundWork(t *testing.T) {
	now := time.Now().UTC()
	ts := now.Add(-20 * time.Second).Format(time.RFC3339Nano)

	writeTranscript := func(name string, lines string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Case 1: Agent launched background command (RUNNING) and paused waiting for wakeup -> true
	pRunning := writeTranscript("running.jsonl",
		`{"type":"USER_INPUT","status":"DONE","created_at":"`+ts+`"}`+"\n"+
			`{"type":"PLANNER_RESPONSE","status":"DONE","created_at":"`+ts+`"}`+"\n"+
			`{"type":"GENERIC","status":"RUNNING","created_at":"`+ts+`"}`+"\n"+
			`{"type":"PLANNER_RESPONSE","status":"DONE","created_at":"`+ts+`"}`+"\n",
	)
	if ok, _ := HasPendingBackgroundWork(pRunning, now); !ok {
		t.Fatalf("expected pending background work = true when RUNNING has no subsequent SYSTEM_MESSAGE")
	}

	// Case 2: Wakeup SYSTEM_MESSAGE arrived after RUNNING step -> false (truly done)
	pCompleted := writeTranscript("completed.jsonl",
		`{"type":"USER_INPUT","status":"DONE","created_at":"`+ts+`"}`+"\n"+
			`{"type":"GENERIC","status":"RUNNING","created_at":"`+ts+`"}`+"\n"+
			`{"type":"PLANNER_RESPONSE","status":"DONE","created_at":"`+ts+`"}`+"\n"+
			`{"type":"SYSTEM_MESSAGE","status":"DONE","created_at":"`+ts+`"}`+"\n"+
			`{"type":"PLANNER_RESPONSE","status":"DONE","created_at":"`+ts+`"}`+"\n",
	)
	if ok, _ := HasPendingBackgroundWork(pCompleted, now); ok {
		t.Fatalf("expected pending background work = false after SYSTEM_MESSAGE wakeup")
	}
}

func TestRotatingLoggerCapsTotalDiskUsage(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "summary-requests.jsonl")
	// 3 KB total across 1 active + 2 backups => 1 KB per file.
	logger := NewRotatingLogger(logPath, 3*1024, 2)

	payload := map[string]string{"msg": strings.Repeat("a", 220)}
	for i := 0; i < 40; i++ {
		if err := logger.AppendJSON(payload); err != nil {
			t.Fatalf("AppendJSON(%d): %v", i, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 3 {
		t.Fatalf("expected at most 3 rotated files (active + 2 backups), got %d", len(entries))
	}
	var total int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += fi.Size()
	}
	if total > 3*1024 {
		t.Fatalf("total log bytes = %d > budget %d", total, 3*1024)
	}
}
