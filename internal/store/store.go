package store

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leowzz/agent-sidecar/internal/model"
)

type bgCheckCacheEntry struct {
	modTime time.Time
	size    int64
	running bool
	since   time.Time
}

var (
	repoCacheMu    sync.RWMutex
	repoByConv     = map[string]string{}
	repoByProject  = map[string]string{}
	bgCacheMu      sync.Mutex
	bgCache        = map[string]bgCheckCacheEntry{}
	reWorkspaceTag = regexp.MustCompile(`Workspace:\s*(/[^\s\\"'` + "`" + `\n]+)`)
	reWorkPath     = regexp.MustCompile(`(/(?:Users|home)/[^/\s\\"'` + "`" + `]+/(?:work/(?:wkt/)?|src/|code/|dev/|projects?/|repos?/)[^\s/\\"'` + "`" + `]+)`)
)

// HasPendingBackgroundWork checks whether the latest micro-turn in transcript.jsonl
// (after the last USER_INPUT and last SYSTEM_MESSAGE) contains a step still marked RUNNING,
// indicating a background command or subagent is still active even though runState is IDLE.
func HasPendingBackgroundWork(transcriptPath string, now time.Time) (bool, time.Time) {
	if transcriptPath == "" {
		return false, time.Time{}
	}
	fi, err := os.Stat(transcriptPath)
	if err != nil || fi.IsDir() {
		return false, time.Time{}
	}
	// Stale transcripts untouched for >6h are not actively running background tasks.
	if now.Sub(fi.ModTime()) > 6*time.Hour {
		return false, time.Time{}
	}

	bgCacheMu.Lock()
	if cached, ok := bgCache[transcriptPath]; ok && cached.modTime.Equal(fi.ModTime()) && cached.size == fi.Size() {
		bgCacheMu.Unlock()
		return cached.running, cached.since
	}
	bgCacheMu.Unlock()

	running, since := scanTailForPendingBackground(transcriptPath, fi.Size(), now)

	bgCacheMu.Lock()
	bgCache[transcriptPath] = bgCheckCacheEntry{
		modTime: fi.ModTime(),
		size:    fi.Size(),
		running: running,
		since:   since,
	}
	bgCacheMu.Unlock()
	return running, since
}

func scanTailForPendingBackground(path string, fileSize int64, now time.Time) (bool, time.Time) {
	f, err := os.Open(path)
	if err != nil {
		return false, time.Time{}
	}
	defer f.Close()

	const maxTailBytes = 128 * 1024
	offset := int64(0)
	if fileSize > maxTailBytes {
		offset = fileSize - maxTailBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, time.Time{}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if offset > 0 {
		scanner.Scan() // discard partial first line
	}

	type stepLite struct {
		Type      string `json:"type"`
		Status    string `json:"status"`
		CreatedAt string `json:"created_at"`
	}
	var steps []stepLite
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var st stepLite
		if json.Unmarshal([]byte(line), &st) == nil && st.Type != "" {
			steps = append(steps, st)
		}
	}

	// Walk backwards until the latest USER_INPUT or SYSTEM_MESSAGE boundary.
	// Any SYSTEM_MESSAGE after a RUNNING step indicates the completion wakeup already arrived.
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if st.Type == "USER_INPUT" || st.Type == "SYSTEM_MESSAGE" {
			return false, time.Time{}
		}
		if st.Status == "RUNNING" {
			ts, err := time.Parse(time.RFC3339Nano, st.CreatedAt)
			if err != nil {
				ts = now
			}
			if now.Sub(ts) > 6*time.Hour {
				return false, time.Time{}
			}
			return true, ts
		}
	}
	return false, time.Time{}
}

// RepoFromPath derives a concise repo name from a workspace path.
func RepoFromPath(p string) string {
	p = strings.TrimSpace(strings.TrimRight(p, "/"))
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	if base == "." || base == "/" || base == "work" || base == "wkt" {
		return ""
	}
	return base
}

// ExtractRepoName reads the first ~20 lines of transcript.jsonl to infer the workspace/repo name.
func ExtractRepoName(transcriptPath string) string {
	if transcriptPath == "" {
		return ""
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 16*1024), 2*1024*1024)
	for i := 0; i < 20 && scanner.Scan(); i++ {
		line := scanner.Text()
		if m := reWorkspaceTag.FindStringSubmatch(line); len(m) > 1 {
			if r := RepoFromPath(m[1]); r != "" {
				return r
			}
		}
		if m := reWorkPath.FindStringSubmatch(line); len(m) > 1 {
			if r := RepoFromPath(m[1]); r != "" {
				return r
			}
		}
	}
	return ""
}

// EnrichRepoNames populates RepoName on sessions using WorkspacePath, cached transcript lookups,
// and projectId -> repoName propagation so every session gets a clean repo label.
func EnrichRepoNames(sessions []model.Session) {
	repoCacheMu.Lock()
	defer repoCacheMu.Unlock()

	for i := range sessions {
		s := &sessions[i]
		if s.RepoName == "" && s.WorkspacePath != "" {
			s.RepoName = RepoFromPath(s.WorkspacePath)
		}
		if s.RepoName == "" {
			if cached, ok := repoByConv[s.ID]; ok {
				s.RepoName = cached
			} else {
				tp := s.TranscriptPath
				if tp == "" {
					tp = DefaultTranscriptPath(s.ID)
				}
				found := ExtractRepoName(tp)
				repoByConv[s.ID] = found
				s.RepoName = found
			}
		}
		if s.RepoName != "" && s.ProjectID != "" {
			repoByProject[s.ProjectID] = s.RepoName
		}
	}

	// Second pass: fill remaining sessions sharing a known ProjectID.
	for i := range sessions {
		s := &sessions[i]
		if s.RepoName == "" && s.ProjectID != "" {
			if r, ok := repoByProject[s.ProjectID]; ok && r != "" {
				s.RepoName = r
			}
		}
		if s.RepoName == "" {
			s.RepoName = "antigravity"
		}
	}
}

// Store manages local atomic JSON files and read-only transcript previews.
type Store struct {
	DataDir string
}

// DefaultDataDir returns ~/.cache/agent-sidecar (overridable via AGENT_SIDECAR_DATA_DIR).
func DefaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("AGENT_SIDECAR_DATA_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "agent-sidecar")
	}
	return filepath.Join(home, ".cache", "agent-sidecar")
}

func New(dataDir string) *Store {
	if dataDir == "" {
		dataDir = DefaultDataDir()
	}
	return &Store{DataDir: dataDir}
}

func (s *Store) SocketPath() string {
	return filepath.Join(s.DataDir, "bridge.sock")
}

func (s *Store) ProbePath() string {
	return filepath.Join(s.DataDir, "probe.json")
}

func (s *Store) SnapshotPath() string {
	return filepath.Join(s.DataDir, "snapshot.json")
}

func (s *Store) SettledPath() string {
	return filepath.Join(s.DataDir, "settled.json")
}

func (s *Store) TitlesPath() string {
	return filepath.Join(s.DataDir, "titles.json")
}

func (s *Store) SummaryLogPath() string {
	return filepath.Join(s.DataDir, "summary-requests.jsonl")
}

// TitleCacheEntry stores a locally cached Chinese summary title (never overwrites Antigravity's title).
type TitleCacheEntry struct {
	DisplayTitle string    `json:"displayTitle"`
	SourceTitle  string    `json:"sourceTitle,omitempty"`
	Model        string    `json:"model,omitempty"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

func (s *Store) LoadTitles() (map[string]TitleCacheEntry, error) {
	out := make(map[string]TitleCacheEntry)
	if err := readJSON(s.TitlesPath(), &out); err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	return out, nil
}

func (s *Store) SaveTitle(convID string, entry TitleCacheEntry) error {
	if convID == "" || strings.TrimSpace(entry.DisplayTitle) == "" {
		return nil
	}
	if err := s.EnsureDirs(); err != nil {
		return err
	}
	cur, _ := s.LoadTitles()
	cur[convID] = entry
	return writeJSONAtomic(s.TitlesPath(), cur)
}

func (s *Store) ApplyTitles(sessions []model.Session) {
	titles, err := s.LoadTitles()
	if err != nil || len(titles) == 0 {
		return
	}
	for i := range sessions {
		if entry, ok := titles[sessions[i].ID]; ok && strings.TrimSpace(entry.DisplayTitle) != "" {
			sessions[i].DisplayTitle = entry.DisplayTitle
		}
	}
}

// ExtractFirstUserMessages reads the first maxMsgs USER_INPUT entries from transcript.jsonl.
func ExtractFirstUserMessages(transcriptPath string, maxMsgs, maxChars int) []string {
	if transcriptPath == "" || maxMsgs <= 0 {
		return nil
	}
	if maxChars <= 0 {
		maxChars = 500
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 4*1024*1024)
	var out []string
	// Scan up to 120 steps from the start to catch the first 2 user messages cleanly.
	for i := 0; i < 120 && scanner.Scan(); i++ {
		var step struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if json.Unmarshal(scanner.Bytes(), &step) != nil {
			continue
		}
		if step.Type != "USER_INPUT" {
			continue
		}
		text := strings.TrimSpace(step.Content)
		if text == "" {
			continue
		}
		out = append(out, truncateRunes(text, maxChars))
		if len(out) >= maxMsgs {
			break
		}
	}
	return out
}

func (s *Store) LoadSettled() (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	if err := readJSON(s.SettledPath(), &out); err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	return out, nil
}

func (s *Store) SetSettled(convID string, settled bool) error {
	if convID == "" {
		return nil
	}
	if err := s.EnsureDirs(); err != nil {
		return err
	}
	cur, _ := s.LoadSettled()
	if settled {
		cur[convID] = time.Now()
	} else {
		delete(cur, convID)
	}
	return writeJSONAtomic(s.SettledPath(), cur)
}

// ApplySettled annotates sessions with local settled state.
// If a previously settled session wakes up (becomes non-idle or gets newer activity),
// it automatically un-settles so active work is never hidden.
func (s *Store) ApplySettled(sessions []model.Session) {
	settledMap, err := s.LoadSettled()
	if err != nil || len(settledMap) == 0 {
		return
	}
	dirty := false
	for i := range sessions {
		sess := &sessions[i]
		if sess.Pinned {
			continue
		}
		ts, ok := settledMap[sess.ID]
		if !ok {
			continue
		}
		wokeUp := sess.Bucket != model.BucketIdle || (!sess.UpdatedAt.IsZero() && sess.UpdatedAt.After(ts.Add(2*time.Second)))
		if wokeUp {
			delete(settledMap, sess.ID)
			dirty = true
			continue
		}
		sess.Settled = true
		sess.SettledAt = ts
	}
	if dirty {
		_ = writeJSONAtomic(s.SettledPath(), settledMap)
	}
}

func (s *Store) hooksDir() string {
	return filepath.Join(s.DataDir, "hooks")
}

func (s *Store) hookFilePath(convID string) string {
	safe := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(convID)
	return filepath.Join(s.hooksDir(), safe+".json")
}

func (s *Store) EnsureDirs() error {
	if err := os.MkdirAll(s.hooksDir(), 0o700); err != nil {
		return err
	}
	return nil
}

func (s *Store) SaveHookState(st *model.HookState) error {
	if st == nil || st.ConversationID == "" {
		return nil
	}
	if err := s.EnsureDirs(); err != nil {
		return err
	}
	return writeJSONAtomic(s.hookFilePath(st.ConversationID), st)
}

func (s *Store) LoadHookState(convID string) (*model.HookState, error) {
	var st model.HookState
	if err := readJSON(s.hookFilePath(convID), &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Store) LoadAllHookStates() (map[string]*model.HookState, error) {
	out := make(map[string]*model.HookState)
	entries, err := os.ReadDir(s.hooksDir())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var st model.HookState
		if err := readJSON(filepath.Join(s.hooksDir(), e.Name()), &st); err != nil {
			continue
		}
		if st.ConversationID != "" {
			cp := st
			out[st.ConversationID] = &cp
		}
	}
	return out, nil
}

func (s *Store) MarkRead(convID string) error {
	st, err := s.LoadHookState(convID)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !st.Unread {
		return nil
	}
	st.Unread = false
	return s.SaveHookState(st)
}

func (s *Store) MarkUnread(convID string) error {
	if convID == "" {
		return nil
	}
	st, err := s.LoadHookState(convID)
	if err != nil || st == nil {
		st = &model.HookState{
			ConversationID: convID,
			LastEvent:      "Stop",
			Source:         "app",
		}
	}
	st.Unread = true
	st.UpdatedAt = time.Now()
	return s.SaveHookState(st)
}

func (s *Store) SaveProbe(report *model.ProbeReport) error {
	if err := s.EnsureDirs(); err != nil {
		return err
	}
	return writeJSONAtomic(s.ProbePath(), report)
}

func (s *Store) LoadProbe() (*model.ProbeReport, error) {
	var r model.ProbeReport
	if err := readJSON(s.ProbePath(), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) SaveSnapshot(snap *model.Snapshot) error {
	if err := s.EnsureDirs(); err != nil {
		return err
	}
	return writeJSONAtomic(s.SnapshotPath(), snap)
}

func (s *Store) LoadSnapshot() (*model.Snapshot, error) {
	var snap model.Snapshot
	if err := readJSON(s.SnapshotPath(), &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// DefaultTranscriptPath returns the standard Antigravity App transcript path for a conversation ID.
func DefaultTranscriptPath(convID string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity", "brain", convID, ".system_generated", "logs", "transcript.jsonl")
}

// ScanLocalBrainSessions builds an offline read-only session list from local Antigravity App brain transcripts
// merged with any recorded hook states.
func (s *Store) ScanLocalBrainSessions(limit int) (*model.Snapshot, error) {
	if limit <= 0 {
		limit = 30
	}
	hooks, _ := s.LoadAllHookStates()
	home, err := os.UserHomeDir()
	if err != nil {
		return &model.Snapshot{GeneratedAt: time.Now(), DataSource: "offline"}, err
	}

	brainRoot := filepath.Join(home, ".gemini", "antigravity", "brain")
	entries, err := os.ReadDir(brainRoot)
	if err != nil && !os.IsNotExist(err) {
		return &model.Snapshot{GeneratedAt: time.Now(), DataSource: "offline"}, err
	}

	type candidate struct {
		id      string
		path    string
		modTime time.Time
	}
	cands := make([]candidate, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tp := filepath.Join(brainRoot, e.Name(), ".system_generated", "logs", "transcript.jsonl")
		fi, statErr := os.Stat(tp)
		if statErr != nil || fi.IsDir() {
			continue
		}
		cands = append(cands, candidate{id: e.Name(), path: tp, modTime: fi.ModTime()})
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].modTime.After(cands[j].modTime)
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}

	now := time.Now()
	sessions := make([]model.Session, 0, len(cands))
	seen := make(map[string]bool, len(cands))
	for _, c := range cands {
		seen[c.id] = true
		hk := hooks[c.id]
		bucket, label, kind, since := model.DeriveBucket("", hk, now, model.DefaultApprovalHeuristicThreshold)
		if hk == nil {
			bucket = model.BucketIdle
			label = "本地记录"
		}
		title := firstUserLine(c.path)
		if title == "" {
			if len(c.id) > 8 {
				title = "session-" + c.id[:8]
			} else {
				title = c.id
			}
		}
		updatedAt := c.modTime
		if hk != nil && hk.UpdatedAt.After(updatedAt) {
			updatedAt = hk.UpdatedAt
		}
		sess := model.Session{
			ID:             c.id,
			Title:          title,
			TranscriptPath: c.path,
			Source:         "app",
			Bucket:         bucket,
			StatusLabel:    label,
			AttentionKind:  kind,
			UpdatedAt:      updatedAt,
			StateSince:     since,
		}
		if hk != nil {
			sess.WorkspacePath = hk.WorkspacePath
			sess.ModelName = hk.ModelName
			sess.PendingTool = hk.PendingTool
			sess.Unread = hk.Unread
			if hk.Source != "" {
				sess.Source = hk.Source
			}
		}
		sessions = append(sessions, sess)
	}

	for id, hk := range hooks {
		if seen[id] || hk == nil {
			continue
		}
		bucket, label, kind, since := model.DeriveBucket("", hk, now, model.DefaultApprovalHeuristicThreshold)
		sessions = append(sessions, model.Session{
			ID:             id,
			Title:          "session-" + id[:min(8, len(id))],
			WorkspacePath:  hk.WorkspacePath,
			TranscriptPath: hk.TranscriptPath,
			ModelName:      hk.ModelName,
			Source:         nonEmpty(hk.Source, "app"),
			Bucket:         bucket,
			StatusLabel:    label,
			AttentionKind:  kind,
			PendingTool:    hk.PendingTool,
			Unread:         hk.Unread,
			UpdatedAt:      hk.UpdatedAt,
			StateSince:     since,
		})
	}

	model.SortSessions(sessions)
	return &model.Snapshot{
		GeneratedAt: now,
		DataSource:  "offline",
		Writable:    false,
		Sessions:    sessions,
	}, nil
}

// ReadTranscriptPreview extracts the most recent user/assistant messages from the tail of transcript.jsonl.
func ReadTranscriptPreview(path string, maxMessages int) ([]model.PreviewMessage, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	if maxMessages <= 0 {
		maxMessages = 8
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	const maxTailBytes = 256 * 1024
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	offset := int64(0)
	if fi.Size() > maxTailBytes {
		offset = fi.Size() - maxTailBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if offset > 0 {
		// Discard partial first line after seek.
		scanner.Scan()
	}

	var msgs []model.PreviewMessage
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var step struct {
			Type      string `json:"type"`
			Content   string `json:"content"`
			CreatedAt string `json:"created_at"`
			Model     string `json:"model"`
		}
		if err := json.Unmarshal([]byte(line), &step); err != nil {
			continue
		}
		text := strings.TrimSpace(step.Content)
		if text == "" {
			continue
		}
		var role string
		switch step.Type {
		case "USER_INPUT":
			role = "user"
		case "PLANNER_RESPONSE":
			role = "assistant"
		default:
			continue
		}
		ts, _ := time.Parse(time.RFC3339Nano, step.CreatedAt)
		msgs = append(msgs, model.PreviewMessage{
			Role:      role,
			Text:      truncateRunes(text, 600),
			CreatedAt: ts,
			Model:     step.Model,
		})
	}
	if len(msgs) > maxMessages {
		msgs = msgs[len(msgs)-maxMessages:]
	}
	return msgs, nil
}

func firstUserLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 16*1024), 1024*1024)
	for i := 0; i < 20 && scanner.Scan(); i++ {
		var step struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			continue
		}
		if step.Type == "USER_INPUT" {
			line := strings.TrimSpace(step.Content)
			if idx := strings.IndexByte(line, '\n'); idx >= 0 {
				line = strings.TrimSpace(line[:idx])
			}
			return truncateRunes(line, 48)
		}
	}
	return ""
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func writeJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
