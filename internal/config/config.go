package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type SummaryConfig struct {
	Enabled            bool   `yaml:"enabled"`
	BaseURL            string `yaml:"base_url"`
	Model              string `yaml:"model"`
	APIKeyEnv          string `yaml:"api_key_env"`
	OnlyNonChinese     bool   `yaml:"only_non_chinese"`
	MaxUserMessages    int    `yaml:"max_user_messages"`
	MaxCharsPerMessage int    `yaml:"max_chars_per_message"`
	Concurrency        int    `yaml:"concurrency"`
	TimeoutSeconds     int    `yaml:"timeout_seconds"`
	LogRequests        bool   `yaml:"log_requests"`
	LogMaxTotalMB      int    `yaml:"log_max_total_mb"`
	LogMaxBackups      int    `yaml:"log_max_backups"`
}

type Config struct {
	StandaloneAddr string        `yaml:"standalone_addr"`
	Summary        SummaryConfig `yaml:"summary"`
	ConfigPath     string        `yaml:"-"`
	EnvLoaded      bool          `yaml:"-"`
}

func Default() *Config {
	return &Config{
		StandaloneAddr: "127.0.0.1:47891",
		Summary: SummaryConfig{
			Enabled:            true,
			BaseURL:            "https://api.deepseek.com",
			Model:              "deepseek-flash",
			APIKeyEnv:          "DEEPSEEK_API_KEY",
			OnlyNonChinese:     true,
			MaxUserMessages:    2,
			MaxCharsPerMessage: 500,
			Concurrency:        3,
			TimeoutSeconds:     15,
			LogRequests:        true,
			LogMaxTotalMB:      30,
			LogMaxBackups:      2,
		},
	}
}

// Load locates config.yaml and sibling .env, loads env vars without overwriting existing ones,
// and unmarshals YAML onto sensible defaults.
func Load(explicitConfigPath string) *Config {
	cfg := Default()
	cfgPath := resolveConfigPath(explicitConfigPath)
	if cfgPath != "" {
		cfg.ConfigPath = cfgPath
		envPath := filepath.Join(filepath.Dir(cfgPath), ".env")
		if loadDotEnv(envPath) {
			cfg.EnvLoaded = true
		}
		if raw, err := os.ReadFile(cfgPath); err == nil {
			_ = yaml.Unmarshal(raw, cfg)
		}
	} else {
		// Fallback: still attempt to load .env from cwd if present.
		if loadDotEnv(".env") {
			cfg.EnvLoaded = true
		}
	}

	if cfg.Summary.BaseURL == "" {
		cfg.Summary.BaseURL = "https://api.deepseek.com"
	}
	if cfg.Summary.Model == "" {
		cfg.Summary.Model = "deepseek-flash"
	}
	if cfg.Summary.APIKeyEnv == "" {
		cfg.Summary.APIKeyEnv = "DEEPSEEK_API_KEY"
	}
	if cfg.Summary.MaxUserMessages <= 0 {
		cfg.Summary.MaxUserMessages = 2
	}
	if cfg.Summary.MaxCharsPerMessage <= 0 {
		cfg.Summary.MaxCharsPerMessage = 500
	}
	if cfg.Summary.Concurrency <= 0 {
		cfg.Summary.Concurrency = 3
	}
	if cfg.Summary.TimeoutSeconds <= 0 {
		cfg.Summary.TimeoutSeconds = 15
	}
	if cfg.Summary.LogMaxTotalMB <= 0 {
		cfg.Summary.LogMaxTotalMB = 30
	}
	if cfg.Summary.LogMaxBackups < 0 {
		cfg.Summary.LogMaxBackups = 2
	}
	return cfg
}

// APIKey resolves the secret from the configured environment variable (never logged or serialized).
func (c *Config) APIKey() string {
	if c == nil || c.Summary.APIKeyEnv == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(c.Summary.APIKeyEnv))
}

func resolveConfigPath(explicit string) string {
	candidates := []string{}
	if v := strings.TrimSpace(explicit); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(os.Getenv("AGENT_SIDECAR_CONFIG")); v != "" {
		candidates = append(candidates, v)
	}
	if exe, err := os.Executable(); err == nil {
		// Standard layout: <repo>/bin/agent-sidecar -> <repo>/config.yaml
		binDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(filepath.Dir(binDir), "config.yaml"),
			filepath.Join(binDir, "config.yaml"),
		)
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "config.yaml"))
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func loadDotEnv(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return true
}
