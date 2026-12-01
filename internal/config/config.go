package config

import "time"

const DefaultModelMaxConcurrentRequests = 4

type Config struct {
	ConfigFile      string `mapstructure:"-"` // Loaded YAML path, used to separate credentials from the fact root.
	Model           Model  `mapstructure:"model"`
	MultimodalModel *Model `mapstructure:"multimodal_model"`
	Storage         struct {
		Path string `mapstructure:"path"`
	} `mapstructure:"storage"`
	Telegram    Telegram `mapstructure:"telegram"`
	Reader      Reader   `mapstructure:"reader"`
	Browser     Browser  `mapstructure:"browser"`
	Agent       Agent    `mapstructure:"agent"`
	Sandbox     Sandbox  `mapstructure:"sandbox"`
	Subagents   Subagent `mapstructure:"subagents"`
	Archive     Archive  `mapstructure:"archive"`
	Personal    Personal `mapstructure:"personal"`
	Logging     Logging  `mapstructure:"logging"`
	ProfilePath string   `mapstructure:"profile_path"`
	LogLevel    string   `mapstructure:"log_level"`
}

type Model struct {
	BaseURL               string        `mapstructure:"base_url"`
	APIKey                string        `mapstructure:"api_key"`
	APIType               ModelAPIType  `mapstructure:"apiType"`
	Name                  string        `mapstructure:"name"`
	ContextWindow         int64         `mapstructure:"context_window"`
	MaxConcurrentRequests int           `mapstructure:"max_concurrent_requests"`
	Timeout               time.Duration `mapstructure:"timeout"`
	MaxOutputTokens       int           `mapstructure:"max_output_tokens"`
}

func (m Model) EffectiveMaxConcurrentRequests() int {
	if m.MaxConcurrentRequests == 0 {
		return DefaultModelMaxConcurrentRequests
	}
	return m.MaxConcurrentRequests
}

type ModelAPIType string

const (
	ModelAPIResponses       ModelAPIType = "responses"
	ModelAPIChatCompletions ModelAPIType = "chat_completions"
)

func (m Model) EffectiveAPIType() ModelAPIType {
	if m.APIType == "" {
		return ModelAPIResponses
	}
	return m.APIType
}

type Personal struct {
	Channel         string        `mapstructure:"channel"`
	Timezone        string        `mapstructure:"timezone"`
	TaskConcurrency int           `mapstructure:"task_concurrency"`
	TaskBudget      time.Duration `mapstructure:"task_budget"`
}

type Telegram struct {
	Token          string  `mapstructure:"token"`
	AllowedUserIDs []int64 `mapstructure:"allowed_user_ids"`
}

type Reader struct {
	Timeout               time.Duration `mapstructure:"timeout"`
	MaxBytes              int64         `mapstructure:"max_bytes"`
	MaxContentChars       int           `mapstructure:"max_content_chars"`
	MaxLinks              int           `mapstructure:"max_links"`
	AllowedNonPublicCIDRs []string      `mapstructure:"allowed_non_public_cidrs"`
}

// Browser 启动独立的 Playwright MCP 会话；HTTP 读取和浏览器读取由模型选择。
type Browser struct {
	Enabled bool     `mapstructure:"enabled"`
	Command string   `mapstructure:"command"`
	Args    []string `mapstructure:"args"`
}

type Agent struct {
	MaxSources    int           `mapstructure:"max_sources"` // 包括入口、原文、补读和失败尝试。
	MaxIterations int           `mapstructure:"max_iterations"`
	Timeout       time.Duration `mapstructure:"timeout"`
	Streaming     bool          `mapstructure:"streaming"`
}

// Subagent contains named roles that reuse the configured model endpoints and
// registered execution modes. An omitted role list selects the built-in roles.
type Subagent struct {
	Roles []SubagentRole `mapstructure:"roles"`
}

// SubagentRole configures one named use of an existing subagent executor.
type SubagentRole struct {
	Name        string   `mapstructure:"name"`
	Executor    string   `mapstructure:"executor"`
	Model       string   `mapstructure:"model"`
	Tools       []string `mapstructure:"tools"`
	Instruction string   `mapstructure:"instruction"`
	Output      string   `mapstructure:"output"`
}

type Logging struct {
	Directory     string `mapstructure:"directory"`
	RotateMiB     int64  `mapstructure:"rotate_mib"`
	MaxTotalMiB   int64  `mapstructure:"max_total_mib"`
	RetentionDays int    `mapstructure:"retention_days"`
}

type Archive struct {
	Enabled         bool   `mapstructure:"enabled"`
	Endpoint        string `mapstructure:"endpoint"`
	Bucket          string `mapstructure:"bucket"`
	Region          string `mapstructure:"region"`
	AccessKeyID     string `mapstructure:"access_key_id"`
	SecretAccessKey string `mapstructure:"secret_access_key"`
}

type Sandbox struct {
	Enabled        bool          `mapstructure:"enabled"`
	Binary         string        `mapstructure:"binary"`
	Image          string        `mapstructure:"image"`
	FactRoot       string        `mapstructure:"fact_root"`
	CPUs           int           `mapstructure:"cpus"`
	MemoryMiB      int           `mapstructure:"memory_mib"`
	DiskGB         int           `mapstructure:"disk_gb"`
	MaxProcesses   int           `mapstructure:"max_processes"`
	OutputBytes    int           `mapstructure:"output_bytes"`
	CommandTimeout time.Duration `mapstructure:"command_timeout"`
	CleanupTimeout time.Duration `mapstructure:"cleanup_timeout"`
}
