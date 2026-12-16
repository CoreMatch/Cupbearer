package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Credentials 是编排链路的本地凭据（tinyvisor apiKey、部署端点令牌、
// 可选的 GitHub 下载令牌）。只从编排器配置指定的本地文件读取：
// 文件不进仓库，权限建议 0600。任何凭据都不得写入 Manifest 或配置文件。
type Credentials struct {
	TinyvisorAPIKey string `json:"tinyvisor_api_key"`
	DeployToken     string `json:"deploy_token"`
	// OperatorToken 是目标侧操作员批准权威（站点收养/退役的 X-Operator-Token），
	// 与 deploy_token 独立：CI 令牌与部署令牌都无法满足它（契约 1.23.0）。
	OperatorToken string `json:"operator_token,omitempty"`
	GithubToken   string `json:"github_token"`
	// GrailRootPublicKey 是验证 Grail 签名的信任锚（根公钥，base64）。
	// 带外分发、本地钉住；绝不进 Manifest（公钥不是机密，但信任锚必须
	// 与其他凭据同渠道管理，避免清单成为攻击面）。
	GrailRootPublicKey string `json:"grail_root_public_key,omitempty"`
	// GrailReadToken 是读取 Grail 非公开渠道（ci/candidate，或非公开
	// 节点的 release）的读凭据；公开节点的 release 可留空匿名读。
	GrailReadToken string `json:"grail_read_token,omitempty"`
	// SmokeSecrets 存放部署后冒烟验证引用的密钥值：
	// Manifest 的 facts.smoke 以 ${secret:<name>} 引用这里的键，
	// 密钥本身只存在于凭据文件，绝不进 Manifest。
	SmokeSecrets map[string]string `json:"smoke_secrets,omitempty"`
}

// LoadCredentials 读取凭据文件。文件不存在时返回空凭据（不视为错误），
// 由调用方按 fail-closed 语义处理（例如部署端点拒绝服务）。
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
		return nil, err
	}

	if err := json.Unmarshal(data, creds); err != nil {
		return nil, err
	}
	return creds, nil
}

// SaveCredentials 原子写入凭据文件（0600，目录 0700）。
// 用于首跑时把自动生成的 deploy_token 落盘（只记指纹到日志，不写明文）。
func SaveCredentials(path string, creds *Credentials) error {
	if path == "" {
		return fmt.Errorf("credentials path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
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
