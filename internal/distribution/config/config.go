// Package config 装载节点配置（YAML）与凭据（JSON，0600）。
//
// 纪律（与生态一致）：凭据只存在于本地凭据文件，绝不进仓库、
// 绝不进任何对外响应；配置为空时保持明确的默认行为。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"github.com/goccy/go-yaml"
)

// 默认值。
const (
	DefaultListen             = "127.0.0.1:2780"
	DefaultMaxArtifactBytes   = int64(1) << 30 // 1 GiB
	DefaultSyncIntervalSecond = 60
)

// Config 是节点配置。
type Config struct {
	Node    NodeConfig    `yaml:"node"`
	Mirror  MirrorConfig  `yaml:"mirror"`
	Website WebsiteConfig `yaml:"website,omitempty"`
}

// NodeConfig 是节点自身参数。
type NodeConfig struct {
	// Role 为 root（原站）或 mirror（下级镜像）。
	Role    string `yaml:"role"`
	Listen  string `yaml:"listen"`
	Public  bool   `yaml:"public"` // 公开节点：release 匿名可读
	DataDir string `yaml:"data_dir"`
	Limits  Limits `yaml:"limits"`
	// ManagedBy 为 internal（缺省）时策略面可把变更写回本配置文件；
	// 为 external 时配置由外部部署器管理，策略写面显式拒绝。
	ManagedBy string `yaml:"managed_by,omitempty"`
	// Description 是节点自述（状态页与下游配置指引展示）。
	Description string `yaml:"description,omitempty"`
}

// Limits 是兜底限制（D10：消费方默认信任上游，节点单方执行）。
type Limits struct {
	// MaxArtifactBytes 为单产物大小上限；0 = 用默认值 1 GiB。
	MaxArtifactBytes int64 `yaml:"max_artifact_bytes"`
	// SyncMinIntervalSeconds limits metadata polling per authenticated downstream. Zero disables it.
	SyncMinIntervalSeconds int `yaml:"sync_min_interval_seconds,omitempty"`
}

// MirrorConfig 仅 mirror 角色使用。
type MirrorConfig struct {
	UpstreamBaseURL     string                   `yaml:"upstream_base_url"`
	SyncIntervalSeconds int                      `yaml:"sync_interval_seconds"`
	Channels            map[string]ChannelPolicy `yaml:"channels"`
	// Enabled 是同步总开关的显式覆盖；nil（缺省）= 配了上游即启用。
	// 策略面 apply 写回这里，停用轮询不必重启，也不动上游地址。
	Enabled *bool `yaml:"enabled,omitempty"`
	// Storage 是本地保留与容量预算（策略面的 storage 段）。
	Storage StorageConfig `yaml:"storage,omitempty"`
}

// StorageConfig 是镜像本地内容的保留策略。
type StorageConfig struct {
	// RetainUnlisted 保留上游不再列出的本地内容（不因同步而删除）。
	RetainUnlisted bool `yaml:"retain_unlisted,omitempty"`
	// AllowMissingDeclared 容忍上游声明过但已缺失的版本，不让整轮同步失败。
	AllowMissingDeclared bool `yaml:"allow_missing_declared,omitempty"`
	// DiskBudgetBytes 是本地字节预算；0 = 不设预算。
	DiskBudgetBytes int64 `yaml:"disk_budget_bytes,omitempty"`
}

// WebsiteConfig 是公开镜像目录站（规格 §3）。它是独立开关：开启站点
// 本身从不让匿名产物读取变得可用，关闭站点也不影响既有读取规则。
type WebsiteConfig struct {
	// Enabled 缺省关闭（false）：关闭时每个页面路径都是 404。
	Enabled bool `yaml:"enabled,omitempty"`
	// Exposure: full（整个目录）| upstream（跟随父级暴露面）| limited（显式白名单）。
	Exposure string `yaml:"exposure,omitempty"`
	// Projects 是 limited 模式的项目白名单。
	Projects []string `yaml:"projects,omitempty"`
	// BasePath 是站点挂载前缀，缺省 /_mirror。
	BasePath string `yaml:"base_path,omitempty"`
	// CacheBoundSeconds 是前缓存可保留已撤回列表/停用页的最长时间。
	CacheBoundSeconds int `yaml:"cache_bound_seconds,omitempty"`
}

// DefaultWebsiteBasePath 是站点缺省挂载前缀（与规格 §3.1 一致）。
const DefaultWebsiteBasePath = "/_mirror"

// DefaultCacheBoundSeconds 是缺省缓存上界。
const DefaultCacheBoundSeconds = 60

// ChannelPolicy 是单渠道的镜像策略。
type ChannelPolicy struct {
	// Policy: full（全量）| subscribe（按项目订阅）| none（不镜像）。
	Policy   string   `yaml:"policy"`
	Projects []string `yaml:"projects,omitempty"`
}

// EffectiveMaxArtifactBytes 返回生效的大小上限。
func (c *Config) EffectiveMaxArtifactBytes() int64 {
	if c.Node.Limits.MaxArtifactBytes > 0 {
		return c.Node.Limits.MaxArtifactBytes
	}
	return DefaultMaxArtifactBytes
}

// EffectiveSyncInterval 返回生效的同步周期（秒）。
func (c *Config) EffectiveSyncInterval() int {
	if c.Mirror.SyncIntervalSeconds > 0 {
		return c.Mirror.SyncIntervalSeconds
	}
	return DefaultSyncIntervalSecond
}

// ChannelPolicyOf 返回渠道策略；未声明时：release=full，其余=none。
func (c *Config) ChannelPolicyOf(channel string) ChannelPolicy {
	if p, ok := c.Mirror.Channels[channel]; ok {
		return p
	}
	if channel == "release" {
		return ChannelPolicy{Policy: "full"}
	}
	return ChannelPolicy{Policy: "none"}
}

// MirrorConfigured 报告本节点是否配置了上游（即真正是一台镜像）。
// 策略面与同步触发面都以它判定 mirror_not_configured。
func (c *Config) MirrorConfigured() bool {
	return c.Node.Role == "mirror" && c.Mirror.UpstreamBaseURL != ""
}

// MirrorSyncEnabled 报告生效的同步开关：未配置上游一律为 false；
// 显式 `mirror.enabled` 覆盖缺省值（缺省 = 启用）。
func (c *Config) MirrorSyncEnabled() bool {
	if !c.MirrorConfigured() {
		return false
	}
	if c.Mirror.Enabled == nil {
		return true
	}
	return *c.Mirror.Enabled
}

// ManagedBy 返回配置管理方（internal | external）。
func (c *Config) ManagedBy() string {
	if c.Node.ManagedBy == "external" {
		return "external"
	}
	return "internal"
}

// WebsiteExposed 报告公开目录站是否启用（缺省关闭）。
func (c *Config) WebsiteExposed() bool { return c.Website.Enabled }

// WebsiteExposure 返回生效的暴露模式（缺省 full）。
func (c *Config) WebsiteExposure() string {
	switch c.Website.Exposure {
	case "upstream", "limited":
		return c.Website.Exposure
	}
	return "full"
}

// EffectiveWebsiteBasePath 返回站点挂载前缀（缺省 /_mirror）。
func (c *Config) EffectiveWebsiteBasePath() string {
	if c.Website.BasePath != "" {
		return c.Website.BasePath
	}
	return DefaultWebsiteBasePath
}

// EffectiveCacheBoundSeconds 返回缓存上界（缺省 60）。
func (c *Config) EffectiveCacheBoundSeconds() int {
	if c.Website.CacheBoundSeconds > 0 {
		return c.Website.CacheBoundSeconds
	}
	return DefaultCacheBoundSeconds
}

// Save 原子写回节点配置文件（0600 起于既有文件权限，缺省 0644）。
// 策略应用只经此路径落盘：不新增配置文件、不写凭据。
func Save(path string, c *Config) error {
	if path == "" {
		return errors.New("config path is empty")
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".cupbearer.tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// Clone 深拷贝配置，使策略预览在候选配置上计算而不触碰生效值。
func (c *Config) Clone() *Config {
	out := *c
	out.Mirror.Channels = make(map[string]ChannelPolicy, len(c.Mirror.Channels))
	for k, v := range c.Mirror.Channels {
		v.Projects = append([]string(nil), v.Projects...)
		out.Mirror.Channels[k] = v
	}
	out.Website.Projects = append([]string(nil), c.Website.Projects...)
	if c.Mirror.Enabled != nil {
		enabled := *c.Mirror.Enabled
		out.Mirror.Enabled = &enabled
	}
	return &out
}

// Validate 校验配置的基本一致性（显式失败，不静默纠正）。
func (c *Config) Validate() error {
	switch c.Node.Role {
	case "root":
		if c.Mirror.UpstreamBaseURL != "" {
			return fmt.Errorf("mirror.upstream_base_url must be omitted for role=root")
		}
	case "mirror":
		upstream, err := url.Parse(c.Mirror.UpstreamBaseURL)
		if err != nil || upstream.Hostname() == "" || (upstream.Scheme != "http" && upstream.Scheme != "https") ||
			upstream.User != nil || upstream.ForceQuery || upstream.RawQuery != "" || upstream.Fragment != "" {
			return fmt.Errorf("mirror.upstream_base_url must be a Cupbearer HTTP(S) base URL for role=mirror")
		}
	default:
		return fmt.Errorf("node.role must be root or mirror, got %q", c.Node.Role)
	}
	if c.Node.DataDir == "" {
		return fmt.Errorf("node.data_dir is required")
	}
	if c.Node.Limits.SyncMinIntervalSeconds < 0 {
		return fmt.Errorf("node.limits.sync_min_interval_seconds must be non-negative")
	}
	for ch, p := range c.Mirror.Channels {
		switch p.Policy {
		case "full", "subscribe", "none":
		default:
			return fmt.Errorf("mirror.channels.%s.policy must be full|subscribe|none, got %q", ch, p.Policy)
		}
	}
	if c.Mirror.SyncIntervalSeconds < 0 {
		return fmt.Errorf("mirror.sync_interval_seconds must be non-negative")
	}
	if c.Mirror.Storage.DiskBudgetBytes < 0 {
		return fmt.Errorf("mirror.storage.disk_budget_bytes must be non-negative")
	}
	switch c.Node.ManagedBy {
	case "", "internal", "external":
	default:
		return fmt.Errorf("node.managed_by must be internal or external, got %q", c.Node.ManagedBy)
	}
	switch c.Website.Exposure {
	case "", "full", "upstream", "limited":
	default:
		return fmt.Errorf("website.exposure must be full|upstream|limited, got %q", c.Website.Exposure)
	}
	if c.Website.BasePath != "" && !cleanBasePath(c.Website.BasePath) {
		return fmt.Errorf("website.base_path must be an absolute path without dots or trailing slash, got %q", c.Website.BasePath)
	}
	if c.Website.CacheBoundSeconds < 0 {
		return fmt.Errorf("website.cache_bound_seconds must be non-negative")
	}
	if c.Node.Limits.SyncMinIntervalSeconds > 0 && c.Mirror.SyncIntervalSeconds > 0 &&
		c.Mirror.SyncIntervalSeconds < c.Node.Limits.SyncMinIntervalSeconds {
		// 自欺条款：本节点对下游施加的下限不得小于自己的同步周期。
		return fmt.Errorf("node.limits.sync_min_interval_seconds must not exceed mirror.sync_interval_seconds")
	}
	return nil
}

// cleanBasePath 校验挂载前缀是干净的绝对路径（"/" 或 /a/b 形式）。
func cleanBasePath(p string) bool {
	if p == "/" {
		return true
	}
	if !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Load 读取并校验配置文件。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if cfg.Node.Listen == "" {
		cfg.Node.Listen = DefaultListen
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// TokenEntry 是一个命名令牌及其渠道范围（空 = 全部渠道）。
type TokenEntry struct {
	Name     string   `json:"name"`
	Token    string   `json:"token"`
	Channels []string `json:"channels,omitempty"`
}

// Credentials 是节点凭据（0600，绝不进仓库）。
//
// root 节点：AdminToken + RootPrivateKey + ProjectPrivateKeys；
// mirror 节点：NodeID + NodePrivateKey + RootPublicKey（信任锚），
// 可选独立 AdminToken 管理直接下游；
// 读/发布令牌按需。
type Credentials struct {
	AdminToken         string            `json:"admin_token,omitempty"`
	RootPrivateKey     string            `json:"root_private_key,omitempty"`
	ProjectPrivateKeys map[string]string `json:"project_private_keys,omitempty"`
	NodeID             string            `json:"node_id,omitempty"`
	NodePrivateKey     string            `json:"node_private_key,omitempty"`
	RootPublicKey      string            `json:"root_public_key,omitempty"`
	PublishTokens      []TokenEntry      `json:"publish_tokens,omitempty"`
	ReadTokens         []TokenEntry      `json:"read_tokens,omitempty"`
}

// LoadCredentials 读取凭据文件；路径为空或文件不存在返回空凭据，
// 由调用方按 fail-closed 语义处理。
func LoadCredentials(path string) (*Credentials, error) {
	creds := &Credentials{}
	if path == "" {
		return creds, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return creds, nil
		}
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if err := json.Unmarshal(data, creds); err != nil {
		return nil, fmt.Errorf("parse credentials %s: %w", path, err)
	}
	return creds, nil
}

// SaveCredentials 原子写入凭据文件（0600，目录 0700）。
func SaveCredentials(path string, creds *Credentials) error {
	if path == "" {
		return fmt.Errorf("credentials path is empty")
	}
	if err := os.MkdirAll(dirOf(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "."
}
