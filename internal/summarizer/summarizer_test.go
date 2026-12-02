package summarizer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leowzz/agent-sidecar/internal/config"
)

func TestSummarizeCallsEndpointAndCleansTitle(t *testing.T) {
	var gotAuth, gotModel, gotUserContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		for _, m := range body.Messages {
			if m.Role == "user" {
				gotUserContent = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"「PayPal 充值订单未扣款排查。」"}}],"usage":{"prompt_tokens":120,"completion_tokens":16,"total_tokens":136,"prompt_cache_hit_tokens":64}}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_DS_KEY", "sk-dummy-unit-test")
	cfg := config.Default()
	cfg.Summary.BaseURL = srv.URL
	cfg.Summary.Model = "deepseek-flash"
	cfg.Summary.APIKeyEnv = "TEST_DS_KEY"

	logPath := filepath.Join(t.TempDir(), "summary-requests.jsonl")
	sum := New(cfg, logPath)
	got, err := sum.Summarize(context.Background(), Request{
		ConversationID: "conv-1",
		RepoName:       "demo-service",
		RawTitle:       "PayPal Payment Pending Troubleshooting",
		UserMessages:   []string{"帮我排查 PayPal 充值回调没有扣款", "顺便核对一下重试幂等逻辑"},
	})
	if err != nil {
		t.Fatalf("Summarize error: %v", err)
	}
	if gotAuth != "Bearer sk-dummy-unit-test" {
		t.Fatalf("auth header = %q", gotAuth)
	}
	if gotModel != "deepseek-flash" {
		t.Fatalf("model = %q", gotModel)
	}
	if !strings.Contains(gotUserContent, "仓库: demo-service") ||
		!strings.Contains(gotUserContent, "原标题: PayPal Payment Pending Troubleshooting") ||
		!strings.Contains(gotUserContent, "用户消息1:") ||
		!strings.Contains(gotUserContent, "用户消息2:") {
		t.Fatalf("unexpected prompt content:\n%s", gotUserContent)
	}
	if got != "PayPal 充值订单未扣款排查" {
		t.Fatalf("cleaned title = %q, want %q", got, "PayPal 充值订单未扣款排查")
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected summary log at %s: %v", logPath, err)
	}
	logText := string(logBytes)
	if strings.Contains(logText, "sk-dummy-unit-test") {
		t.Fatalf("API key leaked into summary log!")
	}
	if !strings.Contains(logText, `"prompt_tokens":120`) || !strings.Contains(logText, `"displayTitle":"PayPal 充值订单未扣款排查"`) {
		t.Fatalf("unexpected log record: %s", logText)
	}
}
