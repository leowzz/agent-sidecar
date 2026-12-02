package lsclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/leowzz/agent-sidecar/internal/model"
)

// Client calls the local official product.v1.ConversationService Connect HTTP+JSON endpoint.
type Client struct {
	Address    string
	CSRFToken  string
	HTTPClient *http.Client
}

// FromEnv constructs a client from official Antigravity environment variables.
func FromEnv() *Client {
	return &Client{
		Address:   strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS")),
		CSRFToken: strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN")),
		HTTPClient: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (c *Client) Configured() bool {
	return c != nil && c.Address != "" && c.CSRFToken != ""
}

func (c *Client) call(ctx context.Context, method string, reqBody any, respOut any) error {
	if !c.Configured() {
		return errors.New("ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN not set")
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s/product.v1.ConversationService/%s", c.Address, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", c.CSRFToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("ConversationService/%s returned HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if respOut != nil && len(body) > 0 {
		return json.Unmarshal(body, respOut)
	}
	return nil
}

// ListConversations fetches recent top-level conversations.
func (c *Client) ListConversations(ctx context.Context, pageSize int, includeArchived bool) ([]model.RemoteConversation, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	var resp struct {
		Conversations []model.RemoteConversation `json:"conversations"`
		NextPageToken string                     `json:"nextPageToken"`
	}
	err := c.call(ctx, "ListConversations", map[string]any{
		"pageSize":        pageSize,
		"includeArchived": includeArchived,
	}, &resp)
	if err != nil {
		return nil, err
	}
	return resp.Conversations, nil
}

// UpdateAnnotations updates user-editable annotations (pinned, archived, starred, title).
func (c *Client) UpdateAnnotations(ctx context.Context, convID string, annotations map[string]any) error {
	return c.call(ctx, "UpdateConversation", map[string]any{
		"conversationId": convID,
		"annotations":    annotations,
	}, nil)
}
