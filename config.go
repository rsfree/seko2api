package main

// config.go — 配置加载：config.json（0600）+ 环境变量覆盖。
//
//	SEKO2API_LISTEN     监听地址，覆盖 listen
//	SEKO2API_API_KEYS   逗号分隔的 API Key，覆盖 api_keys
//	SEKO2API_TOKEN      单个账号的 Bearer token（localStorage $_Seko_AI_Token）
//	SEKO2API_USER_ID    单个账号的 user id
//	SEKO2API_CLIENTID   单个账号的 clientid
//	SEKO2API_CANVAS_ID  可选：指定画布 id
//
// 环境变量存在的意义：机器上只放 token，不把凭据写进仓库里的配置文件。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Listen                  string    `json:"listen"`
	APIKeys                 []string  `json:"api_keys"`
	DefaultModel            string    `json:"default_model"`
	Accounts                []Account `json:"accounts"`
	PollIntervalMS          int       `json:"poll_interval_ms"`
	GenerationTimeoutS      int       `json:"generation_timeout_s"`
	MaxConcurrentPerAccount int       `json:"max_concurrent_per_account"`
	// 方舟协议面（/api/v3/contents/generations/tasks）
	TaskStorePath      string `json:"task_store_path"`       // 任务持久化文件（默认 data/ark_tasks.json）
	ArkWorkerIntervalS int    `json:"ark_worker_interval_s"` // 后台协调器周期（秒）；0 = 关闭（默认）
	ArtifactWaitS      int    `json:"artifact_wait_s"`       // 产物闸门：报成功但无产物的最长等待（秒，默认 120）
	// 产物转存（把上游 video_url 的 mp4 抓回本地，用带签名的自有 URL 交付）
	ArtifactDir           string `json:"artifact_dir"`             // 存放目录（默认 data/artifacts；填 "-" 关闭转存）
	ArtifactBaseURL       string `json:"artifact_base_url"`        // 对外下载基址（如 https://seko.1task.cn）；空 = 按创建请求的 scheme+host
	ArtifactFetchTimeoutS int    `json:"artifact_fetch_timeout_s"` // 单个产物抓取超时（秒，默认 120）
	ArtifactMaxMB         int    `json:"artifact_max_mb"`          // 单个产物大小上限（MB，默认 512）
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8790"
	}
	if c.DefaultModel == "" {
		c.DefaultModel = "seko-nb3"
	}
	if c.PollIntervalMS <= 0 {
		c.PollIntervalMS = 1500
	}
	if c.GenerationTimeoutS <= 0 {
		c.GenerationTimeoutS = 120
	}
	if c.MaxConcurrentPerAccount <= 0 {
		c.MaxConcurrentPerAccount = 4
	}
	if c.TaskStorePath == "" {
		c.TaskStorePath = "data/ark_tasks.json"
	}
	if c.ArtifactWaitS <= 0 {
		c.ArtifactWaitS = 120
	}
	if c.ArtifactDir == "" {
		c.ArtifactDir = filepath.Join(filepath.Dir(c.TaskStorePath), "artifacts")
	}
	if c.ArtifactFetchTimeoutS <= 0 {
		c.ArtifactFetchTimeoutS = 120
	}
	if c.ArtifactMaxMB <= 0 {
		c.ArtifactMaxMB = 512
	}
}

func (c *Config) PollInterval() time.Duration {
	return time.Duration(c.PollIntervalMS) * time.Millisecond
}
func (c *Config) GenerationTimeout() time.Duration {
	return time.Duration(c.GenerationTimeoutS) * time.Second
}
func (c *Config) ArkWorkerInterval() time.Duration {
	return time.Duration(c.ArkWorkerIntervalS) * time.Second
}
func (c *Config) ArtifactWait() time.Duration {
	return time.Duration(c.ArtifactWaitS) * time.Second
}
func (c *Config) ArtifactFetchTimeout() time.Duration {
	return time.Duration(c.ArtifactFetchTimeoutS) * time.Second
}
func (c *Config) ArtifactEnabled() bool { return c.ArtifactDir != "" && c.ArtifactDir != "-" }
func (c *Config) ArtifactMaxBytes() int64 {
	return int64(c.ArtifactMaxMB) << 20
}

// LoadConfig 读取配置文件；文件不存在时允许完全靠环境变量启动。
func LoadConfig(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, cfg); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	// env overrides
	if v := strings.TrimSpace(os.Getenv("SEKO2API_LISTEN")); v != "" {
		cfg.Listen = v
	}
	if v := strings.TrimSpace(os.Getenv("SEKO2API_API_KEYS")); v != "" {
		cfg.APIKeys = splitNonEmpty(v)
	}
	if v := strings.TrimSpace(os.Getenv("SEKO2API_TASK_STORE_PATH")); v != "" {
		cfg.TaskStorePath = v
	}
	if v := strings.TrimSpace(os.Getenv("SEKO2API_ARK_WORKER_INTERVAL_S")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.ArkWorkerIntervalS = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("SEKO2API_ARTIFACT_DIR")); v != "" {
		cfg.ArtifactDir = v
	}
	if v := strings.TrimSpace(os.Getenv("SEKO2API_ARTIFACT_BASE_URL")); v != "" {
		cfg.ArtifactBaseURL = v
	}
	if tok := strings.TrimSpace(os.Getenv("SEKO2API_TOKEN")); tok != "" {
		cfg.Accounts = append(cfg.Accounts, Account{
			Name:     "env",
			Token:    tok,
			UserID:   strings.TrimSpace(os.Getenv("SEKO2API_USER_ID")),
			ClientID: strings.TrimSpace(os.Getenv("SEKO2API_CLIENTID")),
			CanvasID: strings.TrimSpace(os.Getenv("SEKO2API_CANVAS_ID")),
		})
	}
	cfg.applyDefaults()
	if len(cfg.APIKeys) == 0 {
		return nil, fmt.Errorf("api_keys is empty: set api_keys in config or SEKO2API_API_KEYS")
	}
	if len(cfg.Accounts) == 0 {
		return nil, fmt.Errorf("no accounts: put accounts[] in config or set SEKO2API_TOKEN / SEKO2API_USER_ID / SEKO2API_CLIENTID")
	}
	names := make(map[string]bool, len(cfg.Accounts))
	for i := range cfg.Accounts {
		a := &cfg.Accounts[i]
		if a.Name == "" {
			a.Name = fmt.Sprintf("acct-%d", i+1)
		}
		if names[a.Name] {
			return nil, fmt.Errorf("duplicate account name %q", a.Name)
		}
		names[a.Name] = true
	}
	for _, a := range cfg.Accounts {
		if a.Token == "" || a.UserID == "" || a.ClientID == "" {
			return nil, fmt.Errorf("account %q: token / user_id / clientid are all required", a.Name)
		}
	}
	if m := FindModel(cfg.DefaultModel); m == nil {
		return nil, fmt.Errorf("default_model %q is not a known model", cfg.DefaultModel)
	}
	return cfg, nil
}

func splitNonEmpty(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
