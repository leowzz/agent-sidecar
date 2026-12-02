package webui

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

//go:embed index.html
var IndexHTML string

// LoadIndexHTML returns the live HTML file when AGENT_SIDECAR_HTML_PATH is set (for instant UI iteration),
// falling back to the embedded IndexHTML.
func LoadIndexHTML() []byte {
	if p := strings.TrimSpace(os.Getenv("AGENT_SIDECAR_HTML_PATH")); p != "" {
		if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
			return data
		}
	}
	return []byte(IndexHTML)
}

// UIVersion returns a short content hash of the active index.html so open iframes can auto-reload on updates.
func UIVersion() string {
	sum := sha256.Sum256(LoadIndexHTML())
	return hex.EncodeToString(sum[:6])
}

// LoadPreloadJS loads Antigravity's official sidecar_sdk preload.js from the standard install paths.
func LoadPreloadJS() ([]byte, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	candidates := []string{
		filepath.Join(home, ".gemini", "config", "node_modules", "sidecar_sdk", "preload.js"),
		filepath.Join(home, ".gemini", "antigravity", "lib", "node_modules", "sidecar_sdk", "preload.js"),
	}
	for _, p := range candidates {
		if data, readErr := os.ReadFile(p); readErr == nil && len(data) > 0 {
			return data, nil
		}
	}
	return []byte("// sidecar preload.js not found\n"), os.ErrNotExist
}
