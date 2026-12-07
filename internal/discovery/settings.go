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

func readLiveSettings(dir string, m *manifest.Manifest) (*LiveSettings, string) {
	if m.Kind != "service" || m.Facts.Health.HTTP == nil || m.Facts.Health.HTTP.PortName != "http" {
		return nil, "缺少可识别的 HTTP 主监听器"
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "部署目录无法读取"
	}
	defer root.Close()
	var settings *LiveSettings
	for _, config := range m.Facts.Config {
		if !filepath.IsLocal(config.Path) {
			return nil, "配置文件路径超出服务目录"
		}
		info, err := root.Stat(config.Path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > MaxConfigBytes {
			return nil, "无法读取清单声明的配置文件：" + config.Path
		}
		file, err := root.Open(config.Path)
		if err != nil {
			return nil, "无法打开配置文件：" + config.Path
		}
		data, err := io.ReadAll(io.LimitReader(file, MaxConfigBytes+1))
		file.Close()
		if err != nil || len(data) > MaxConfigBytes {
			return nil, "配置文件读取失败：" + config.Path
		}
		var cfg struct {
			Server map[string]any `yaml:"server"`
			OAuth  struct {
				Issuer string `yaml:"issuer"`
			} `yaml:"oauth2"`
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, "配置文件解析失败：" + config.Path
		}
		var ports []int
		for _, key := range []string{"port", "listen_addr", "listen", "addr"} {
			ports = appendUniqueInts(ports, asPort(cfg.Server[key]), hostPort(cfg.Server[key]))
		}
		if len(ports) == 0 {
			continue
		}
		if len(ports) > 1 || settings != nil {
			return nil, "配置中有多个 HTTP 主监听器，请检查服务配置"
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
		return nil, "在清单声明的服务配置中未读到 HTTP 主监听端口"
	}
	snapshot, err := json.Marshal([]any{dir, m.Project, m.DisplayName, m.Baremetal.Process.Manager, m.Facts.Health.HTTP, settings})
	if err != nil {
		return nil, "无法生成接管预览"
	}
	digest := sha256.Sum256(snapshot)
	settings.Revision = hex.EncodeToString(digest[:])
	return settings, ""
}
