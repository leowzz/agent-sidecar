package summarizer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/leowzz/agent-sidecar/internal/config"
	"github.com/leowzz/agent-sidecar/internal/store"
)

const systemPrompt = "你是会话标题摘要助手。根据提供的仓库名、原英文标题和用户前两条消息，生成一个精准、易区分的中文会话标题。要求：1）控制在 10-18 个汉字以内（必要的技术专有名词可保留英文，如 PayPal、Nacos、CI、API）；2）直接输出标题文本，不要引号、编号、句号或任何解释。"

type Request struct {
	ConversationID string
	RepoName       string
	RawTitle       string
	UserMessages   []string
	Force          bool
}

type TokenUsage struct {
	PromptTokens          int `json:"prompt_tokens,omitempty"`
	CompletionTokens      int `json:"completion_tokens,omitempty"`
	TotalTokens           int `json:"total_tokens,omitempty"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens,omitempty"`
}

type RequestLogRecord struct {
	Timestamp      string      `json:"timestamp"`
	ConversationID string      `json:"conversationId"`
	Trigger        string      `json:"trigger"` // "auto" | "manual"
	RepoName       string      `json:"repoName,omitempty"`
	RawTitle       string      `json:"rawTitle,omitempty"`
	Model          string      `json:"model"`
	Endpoint       string      `json:"endpoint"`
	HTTPStatus     int         `json:"httpStatus,omitempty"`
	DurationMs     int64       `json:"durationMs"`
	UserPrompt     string      `json:"userPrompt"`
	DisplayTitle   string      `json:"displayTitle,omitempty"`
	Usage          *TokenUsage `json:"usage,omitempty"`
	Error          string      `json:"error,omitempty"`
}

// Summarizer generates concise Chinese titles via OpenAI-compatible DeepSeek Chat Completions API.
type Summarizer struct {
	cfg        config.SummaryConfig
	apiKey     string
	httpClient *http.Client
	logger     *store.RotatingLogger

	mu       sync.Mutex
	inFlight map[string]bool
	backoff  map[string]time.Time
	sem      chan struct{}
}

func New(cfg *config.Config, logPath string) *Summarizer {
	if cfg == nil {
		cfg = config.Default()
	}
	conc := cfg.Summary.Concurrency
	if conc <= 0 {
		conc = 3
	}
	var logger *store.RotatingLogger
	if cfg.Summary.LogRequests && strings.TrimSpace(logPath) != "" {
		maxBytes := int64(cfg.Summary.LogMaxTotalMB) * 1024 * 1024
		logger = store.NewRotatingLogger(logPath, maxBytes, cfg.Summary.LogMaxBackups)
	}
	return &Summarizer{
		cfg:    cfg.Summary,
		apiKey: cfg.APIKey(),
		httpClient: &http.Client{
			Timeout: time.Duration(cfg.Summary.TimeoutSeconds) * time.Second,
		},
		logger:   logger,
		inFlight: map[string]bool{},
		backoff:  map[string]time.Time{},
		sem:      make(chan struct{}, conc),
	}
}

func (s *Summarizer) Enabled() bool {
	return s != nil && s.cfg.Enabled && s.apiKey != ""
}

func (s *Summarizer) Config() config.SummaryConfig {
	return s.cfg
}

// ShouldAutoSummarize checks whether a session title needs automatic summarization.
func (s *Summarizer) ShouldAutoSummarize(rawTitle string) bool {
	if !s.Enabled() {
		return false
	}
	if !s.cfg.OnlyNonChinese {
		return true
	}
	return !HasChinese(rawTitle)
}

// HasChinese reports whether s contains any Han (CJK) characters.
func HasChinese(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// EnqueueAsync schedules background summarization if not already in flight or in failure backoff.
func (s *Summarizer) EnqueueAsync(req Request, onDone func(convID, title string)) {
	if !s.Enabled() || req.ConversationID == "" {
		return
	}
	s.mu.Lock()
	if s.inFlight[req.ConversationID] {
		s.mu.Unlock()
		return
	}
	if !req.Force {
		if until, ok := s.backoff[req.ConversationID]; ok && time.Now().Before(until) {
			s.mu.Unlock()
			return
		}
	}
	s.inFlight[req.ConversationID] = true
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.inFlight, req.ConversationID)
			s.mu.Unlock()
		}()

		s.sem <- struct{}{}
		defer func() { <-s.sem }()

		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.cfg.TimeoutSeconds)*time.Second)
		defer cancel()

		title, err := s.Summarize(ctx, req)
		if err != nil || title == "" {
			s.mu.Lock()
			s.backoff[req.ConversationID] = time.Now().Add(2 * time.Minute)
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		delete(s.backoff, req.ConversationID)
		s.mu.Unlock()
		if onDone != nil {
			onDone(req.ConversationID, title)
		}
	}()
}

// Summarize synchronously calls the configured DeepSeek Chat Completions endpoint
// and writes a size-rotated JSONL audit record (never logging the API key).
func (s *Summarizer) Summarize(ctx context.Context, req Request) (string, error) {
	if !s.Enabled() {
		return "", errors.New("summarizer not enabled or API key missing")
	}
	userPrompt := BuildUserPrompt(req, s.cfg.MaxUserMessages, s.cfg.MaxCharsPerMessage)
	if userPrompt == "" {
		return "", errors.New("empty summary input")
	}

	endpoint := strings.TrimRight(s.cfg.BaseURL, "/") + "/v1/chat/completions"
	trigger := "auto"
	if req.Force {
		trigger = "manual"
	}
	started := time.Now()
	rec := RequestLogRecord{
		Timestamp:      started.Format(time.RFC3339Nano),
		ConversationID: req.ConversationID,
		Trigger:        trigger,
		RepoName:       req.RepoName,
		RawTitle:       req.RawTitle,
		Model:          s.cfg.Model,
		Endpoint:       endpoint,
		UserPrompt:     userPrompt,
	}
	defer func() {
		rec.DurationMs = time.Since(started).Milliseconds()
		if s.logger != nil {
			_ = s.logger.AppendJSON(rec)
		}
	}()

	bodyObj := map[string]any{
		"model":       s.cfg.Model,
		"temperature": 0.2,
		"max_tokens":  48,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	payload, err := json.Marshal(bodyObj)
	if err != nil {
		rec.Error = err.Error()
		return "", err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		rec.Error = err.Error()
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+s.apiKey)

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		rec.Error = err.Error()
		return "", err
	}
	defer resp.Body.Close()

	rec.HTTPStatus = resp.StatusCode
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		rec.Error = err.Error()
		return "", err
	}
	if resp.StatusCode >= 300 {
		err = fmt.Errorf("deepseek API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		rec.Error = err.Error()
		return "", err
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *TokenUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		rec.Error = err.Error()
		return "", err
	}
	rec.Usage = parsed.Usage
	if len(parsed.Choices) == 0 {
		err = errors.New("deepseek API returned empty choices")
		rec.Error = err.Error()
		return "", err
	}
	cleaned := CleanTitle(parsed.Choices[0].Message.Content)
	if cleaned == "" {
		err = errors.New("deepseek API returned blank title")
		rec.Error = err.Error()
		return "", err
	}
	rec.DisplayTitle = cleaned
	return cleaned, nil
}

func BuildUserPrompt(req Request, maxMsgs, maxChars int) string {
	var b strings.Builder
	if r := strings.TrimSpace(req.RepoName); r != "" {
		b.WriteString("仓库: ")
		b.WriteString(r)
		b.WriteString("\n")
	}
	if t := strings.TrimSpace(req.RawTitle); t != "" {
		b.WriteString("原标题: ")
		b.WriteString(t)
		b.WriteString("\n")
	}
	if maxMsgs <= 0 {
		maxMsgs = 2
	}
	if maxChars <= 0 {
		maxChars = 500
	}
	count := 0
	for _, msg := range req.UserMessages {
		m := strings.TrimSpace(msg)
		if m == "" {
			continue
		}
		count++
		if count > maxMsgs {
			break
		}
		runes := []rune(m)
		if len(runes) > maxChars {
			m = string(runes[:maxChars]) + "…"
		}
		b.WriteString(fmt.Sprintf("用户消息%d: %s\n", count, m))
	}
	return strings.TrimSpace(b.String())
}

func CleanTitle(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	s = strings.Trim(s, `"'`+"`「」『』《》【】")
	s = strings.TrimRight(s, "。.!！;；")
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > 36 {
		s = string(runes[:36])
	}
	return s
}
