package discovery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"github.com/goccy/go-yaml"
)

// LiveSettings contains only the non-secret fields needed for read-only adoption.
type LiveSettings struct {
	Revision     string `json:"revision,omitempty"`
	Config       string `json:"config"`
	Port         int    `json:"port"`
	PublicOrigin string `json:"public_origin,omitempty"`
	Version      string `json:"version"`
}

// readLiveSettings 读取接管预览所需的非机密配置；失败时返回带
// discovery_settings_* 字典键的结构化文案（Text 为原中文错误，成功时为零值）。
func readLiveSettings(dir string, m *manifest.Manifest) (*LiveSettings, models.Message) {
	if m.Kind != "service" || m.Facts.Health.HTTP == nil || m.Facts.Health.HTTP.PortName != "http" {
		return nil, models.Msg("discovery_settings_missing_http_listener", "缺少可识别的 HTTP 主监听器", nil)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, models.Msg("discovery_settings_dir_unreadable", "部署目录无法读取", map[string]any{"cause": err.Error()})
	}
	defer root.Close()
	var settings *LiveSettings
	for _, config := range m.Facts.Config {
		if !filepath.IsLocal(config.Path) {
			return nil, models.Msg("discovery_settings_path_escape", "配置文件路径超出服务目录", map[string]any{"config_path": config.Path})
		}
		info, err := root.Stat(config.Path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > MaxConfigBytes {
			return nil, models.Msg("discovery_settings_config_unreadable", "无法读取清单声明的配置文件："+config.Path, map[string]any{"config_path": config.Path})
		}
		file, err := root.Open(config.Path)
		if err != nil {
			return nil, models.Msg("discovery_settings_config_open_failed", "无法打开配置文件："+config.Path, map[string]any{"config_path": config.Path})
		}
		data, err := io.ReadAll(io.LimitReader(file, MaxConfigBytes+1))
		file.Close()
		if err != nil || len(data) > MaxConfigBytes {
			return nil, models.Msg("discovery_settings_config_read_failed", "配置文件读取失败："+config.Path, map[string]any{"config_path": config.Path})
		}
		var cfg struct {
			Server map[string]any `yaml:"server"`
			OAuth  struct {
				Issuer string `yaml:"issuer"`
			} `yaml:"oauth2"`
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, models.Msg("discovery_settings_config_parse_failed", "配置文件解析失败："+config.Path, map[string]any{"config_path": config.Path, "cause": err.Error()})
		}
		var ports []int
		for _, key := range []string{"port", "listen_addr", "listen", "addr"} {
			ports = appendUniqueInts(ports, asPort(cfg.Server[key]), hostPort(cfg.Server[key]))
		}
		if len(ports) == 0 {
			continue
		}
		if len(ports) > 1 || settings != nil {
			return nil, models.Msg("discovery_settings_multiple_listeners", "配置中有多个 HTTP 主监听器，请检查服务配置", map[string]any{"config_path": config.Path})
		}
		publicURL, _ := cfg.Server["public_url"].(string)
		if publicURL == "" && m.Project == "hrpauth" {
			publicURL = cfg.OAuth.Issuer
		}
		settings = &LiveSettings{Config: config.Path, Port: ports[0], Version: m.ServiceVersion}
		if u, err := url.Parse(strings.TrimSpace(publicURL)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil {
			settings.PublicOrigin = u.Scheme + "://" + u.Host
		}
	}
	if settings == nil {
		return nil, models.Msg("discovery_settings_port_not_found", "在清单声明的服务配置中未读到 HTTP 主监听端口", nil)
	}
	snapshot, err := json.Marshal([]any{dir, m.Project, m.DisplayName, m.Baremetal.Process.Manager, m.Facts.Health.HTTP, settings})
	if err != nil {
		return nil, models.Msg("discovery_settings_preview_failed", "无法生成接管预览", map[string]any{"cause": err.Error()})
	}
	digest := sha256.Sum256(snapshot)
	settings.Revision = hex.EncodeToString(digest[:])
	return settings, models.Message{}
}
