// Package config loads all runtime configuration from environment variables.
// No secrets have defaults; keys must never be hardcoded anywhere.
package config

import (
	"os"
	"path/filepath"
	"strings"
)

// Config is the full runtime configuration, shared by all binaries.
type Config struct {
	// Temporal
	TemporalAddress string // TEMPORAL_ADDRESS, default localhost:7233
	TemporalNS      string // TEMPORAL_NAMESPACE, default "default"
	TaskQueue       string // FORGE_TASK_QUEUE, default "forge"

	// Registry (Postgres projection store)
	DatabaseURL string // DATABASE_URL, e.g. postgres://forge:***@localhost:5433/forge?sslmode=disable

	// LLM (OpenAI-compatible endpoint; point at cmd/mockllm for offline dev)
	LLMBaseURL         string // LLM_BASE_URL, e.g. https://api.openrouter... or http://localhost:8999/v1
	LLMAPIKey          string // LLM_API_KEY (never logged)
	LLMModel           string // LLM_MODEL, cheap text model for score/plan/spec
	JudgeModel         string // LLM_MODEL_JUDGE, vision-capable model for QA judge
	FallbackLLMBaseURL string // LLM_FALLBACK_BASE_URL, optional second endpoint
	FallbackLLMAPIKey  string // LLM_FALLBACK_API_KEY

	// Workspace / artifacts
	WorkspaceRoot string // WORKSPACE_ROOT, default ./workspace (absolute on load)

	// Service addresses
	APIAddr          string // FORGE_API_ADDR, default :8090
	WebAddr          string // FORGE_WEB_ADDR, default :8091
	MetricsAddr      string // FORGE_METRICS_ADDR, default :9102 (worker /metrics)
	DeployBase       string // FORGE_DEPLOY_BASE_URL, e.g. http://localhost:8095/ (static server root)
	DeployStaticAddr string // FORGE_DEPLOY_STATIC_ADDR, default :8095

	// Browser (go-rod CDP connect endpoint of headless-shell in Docker)
	BrowserWS string // BROWSER_WS_URL, default http://localhost:9222

	// Public reachability (WP-10): host the operator's phone can open on
	// the tailnet. Used ONLY for approval queue/card links — the QA deploy
	// keeps DeployBase (FORGE_DEPLOY_BASE_URL) for in-container addressing.
	PublicHost    string // FORGE_PUBLIC_HOST, default "crl-ws-25"
	PublicBaseURL string // FORGE_PUBLIC_BASE_URL, default "http://crl-ws-25:8095/" (static preview root)

	// Telegram approval channel
	TelegramToken string // TELEGRAM_BOT_TOKEN, empty disables the bot
}

// ApprovalsQueueURL is the phone-openable link to the web approval queue
// (WP-10): http://<PublicHost>:<web port>/approvals. The port comes from
// WebAddr (default :8091) so one env (FORGE_PUBLIC_HOST) moves the host.
func (c *Config) ApprovalsQueueURL() string {
	port := "8091"
	if p := strings.TrimSpace(c.WebAddr); p != "" {
		if i := strings.LastIndexByte(p, ':'); i >= 0 {
			if sp := p[i+1:]; sp != "" {
				port = sp
			}
		}
	}
	host := strings.TrimSpace(c.PublicHost)
	if host == "" {
		host = "crl-ws-25"
	}
	return "http://" + host + ":" + port + "/approvals"
}

// Load reads configuration from the environment with safe defaults.
func Load() *Config {
	ws := getenv("WORKSPACE_ROOT", "./workspace")
	if abs, err := filepath.Abs(ws); err == nil {
		ws = abs
	}
	return &Config{
		TemporalAddress:    getenv("TEMPORAL_ADDRESS", "localhost:7233"),
		TemporalNS:         getenv("TEMPORAL_NAMESPACE", "default"),
		TaskQueue:          getenv("FORGE_TASK_QUEUE", "forge"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		LLMBaseURL:         getenv("LLM_BASE_URL", "http://localhost:8999/v1"),
		LLMAPIKey:          os.Getenv("LLM_API_KEY"),
		LLMModel:           getenv("LLM_MODEL", "mock-model"),
		JudgeModel:         getenv("LLM_MODEL_JUDGE", "mock-model-vision"),
		FallbackLLMBaseURL: os.Getenv("LLM_FALLBACK_BASE_URL"),
		FallbackLLMAPIKey:  os.Getenv("LLM_FALLBACK_API_KEY"),
		WorkspaceRoot:      ws,
		APIAddr:            getenv("FORGE_API_ADDR", ":8090"),
		WebAddr:            getenv("FORGE_WEB_ADDR", ":8091"),
		MetricsAddr:        getenv("FORGE_METRICS_ADDR", ":9102"),
		DeployBase:         getenv("FORGE_DEPLOY_BASE_URL", "http://localhost:8095/"),
		DeployStaticAddr:   getenv("FORGE_DEPLOY_STATIC_ADDR", ":8095"),
		BrowserWS:          getenv("BROWSER_WS_URL", "http://localhost:9222"),
		PublicHost:         getenv("FORGE_PUBLIC_HOST", "crl-ws-25"),
		PublicBaseURL:      getenv("FORGE_PUBLIC_BASE_URL", "http://crl-ws-25:8095/"),
		TelegramToken:      os.Getenv("TELEGRAM_BOT_TOKEN"),
	}
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
