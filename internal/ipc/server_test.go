package ipc

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leowzz/agent-sidecar/internal/model"
	"github.com/leowzz/agent-sidecar/internal/store"
)

func TestWebHandlerServesUIAndEnforcesToken(t *testing.T) {
	srv := NewServer(store.New(t.TempDir()), nil)
	srv.UIToken = "secret-test-token"
	srv.snapshot = &model.Snapshot{
		DataSource: "sidecar",
		Writable:   true,
		Sessions: []model.Session{
			{ID: "c1", RepoName: "demo-repo", Title: "测试会话", Bucket: model.BucketIdle},
		},
	}
	h := srv.WebHandler()

	// GET / returns embedded HTML with /preload.js
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `/preload.js`) {
		t.Fatalf("GET / = %d, expected HTML with /preload.js", rec.Code)
	}

	// GET /api/snapshot returns sessions JSON
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"demo-repo"`) {
		t.Fatalf("GET /api/snapshot = %d, body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/read without token is rejected with 401
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/read", bytes.NewBufferString(`{"conversationId":"c1"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/read without token = %d, want 401", rec.Code)
	}

	// POST /api/settle with valid X-Sidecar-Token persists local settled state (without calling LS archive)
	req := httptest.NewRequest(http.MethodPost, "/api/settle", bytes.NewBufferString(`{"conversationId":"c1"}`))
	req.Header.Set("X-Sidecar-Token", "secret-test-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/settle with token = %d, want 200", rec.Code)
	}
	settledMap, err := srv.Store.LoadSettled()
	if err != nil || settledMap["c1"].IsZero() {
		t.Fatalf("expected c1 in local settled.json, got %v (err=%v)", settledMap, err)
	}

	// POST /api/unsettle restores it
	req2 := httptest.NewRequest(http.MethodPost, "/api/unsettle", bytes.NewBufferString(`{"conversationId":"c1"}`))
	req2.Header.Set("X-Sidecar-Token", "secret-test-token")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/unsettle with token = %d, want 200", rec2.Code)
	}
	settledMap2, _ := srv.Store.LoadSettled()
	if _, exists := settledMap2["c1"]; exists {
		t.Fatalf("expected c1 removed from settled.json after unsettle")
	}

	// Standalone handler blocks cross-origin POST and allows loopback POST
	sh := srv.StandaloneHandler()
	badReq := httptest.NewRequest(http.MethodPost, "/api/settle", bytes.NewBufferString(`{"conversationId":"c1"}`))
	badReq.Header.Set("Origin", "https://evil.example.com")
	badRec := httptest.NewRecorder()
	sh.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin standalone POST = %d, want 403", badRec.Code)
	}

	okReq := httptest.NewRequest(http.MethodPost, "/api/settle", bytes.NewBufferString(`{"conversationId":"c1"}`))
	okReq.Header.Set("Origin", "http://127.0.0.1:47891")
	okRec := httptest.NewRecorder()
	sh.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("loopback standalone POST = %d, want 200", okRec.Code)
	}
}
