package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// RotatingLogger writes JSONL records and rotates by size so total disk usage
// across the active file and all rotated backups never exceeds maxTotalBytes.
type RotatingLogger struct {
	path          string
	maxFileBytes  int64
	maxBackups    int
	mu            sync.Mutex
}

// NewRotatingLogger creates a size-bounded JSONL logger.
// Total disk usage is capped at maxTotalBytes across (1 active + maxBackups) files.
func NewRotatingLogger(path string, maxTotalBytes int64, maxBackups int) *RotatingLogger {
	if maxTotalBytes <= 0 {
		maxTotalBytes = 30 * 1024 * 1024
	}
	if maxBackups < 0 {
		maxBackups = 0
	}
	totalFiles := int64(1 + maxBackups)
	maxFileBytes := maxTotalBytes / totalFiles
	if maxFileBytes < 1024 {
		maxFileBytes = 1024
	}
	return &RotatingLogger{
		path:         path,
		maxFileBytes: maxFileBytes,
		maxBackups:   maxBackups,
	}
}

func (l *RotatingLogger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// AppendJSON marshals v as a single JSON line and appends it, rotating first if needed.
func (l *RotatingLogger) AppendJSON(v any) error {
	if l == nil || l.path == "" {
		return nil
	}
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}

	if fi, err := os.Stat(l.path); err == nil && fi.Size() > 0 && fi.Size()+int64(len(line)) > l.maxFileBytes {
		l.rotateLocked()
	}

	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

func (l *RotatingLogger) rotateLocked() {
	if l.maxBackups == 0 {
		_ = os.Remove(l.path)
		return
	}
	// Remove oldest backup if present.
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, l.maxBackups))
	// Shift .(N-1) -> .N down to .1 -> .2.
	for i := l.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", l.path, i)
		dst := fmt.Sprintf("%s.%d", l.path, i+1)
		_ = os.Rename(src, dst)
	}
	_ = os.Rename(l.path, fmt.Sprintf("%s.1", l.path))
}
