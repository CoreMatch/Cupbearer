// site.go 是插件 `site --op <op>` 子命令的客户端：签名 JSON 经 stdin 传入，
// argv 只携带 op 本身（证书 PEM 等敏感负载绝不出现在 argv/env/URL/日志）。
//
// 线格式（与插件 core/site_ops.py 对齐）：
//   - payload 必含 ts（unix 秒）、nonce、signature；
//   - signature = HMAC-SHA256(secret, op + "\n" + ts + "\n" + nonce + "\n" +
//     canonical(payload 去掉 ts/nonce/signature))，hexdigest；
//   - canonical = 递归键排序、紧凑分隔符、不转义非 ASCII 的 JSON；
//   - secret 来自插件 config.json 的 "secret" 键（与 exec 通道同一份配置）；
//   - 变更类 op 必带 execution_id + step_id（插件按此幂等重放）；
//   - stdin 上限 1MiB；终态失败也是 stdout 信封 + 退出码 2，按信封判。
package panelguard

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 插件站点失败码（core/errors.py）：交付层按语义分支，不靠文案匹配。
const (
	CodeSiteNotFound              = "site_not_found"
	CodeSiteBusy                  = "site_busy"
	CodeSiteApprovalRequired      = "site_approval_required"
	CodeSiteCapabilityUnsupported = "site_capability_unsupported"
	CodeSiteDomainConflict        = "site_domain_conflict"
	CodeSiteOwnershipConflict     = "site_ownership_conflict"
	CodeSitePolicyDenied          = "site_policy_denied"
	CodeSiteProducerConflict      = "site_producer_conflict"
	CodeSiteRecoveryFailed        = "site_recovery_failed"
	CodeSiteRemovalUnsafe         = "site_removal_unsafe"
	CodeSiteTLSInvalid            = "site_tls_invalid"
	CodeSiteVerifyFailed          = "site_verify_failed"
)

// siteStdinLimit 是插件 stdin 的硬上限（cli.py 读 1MiB+1 判超限）。
const siteStdinLimit = 1 << 20

// SiteRunner 抽象一次带 stdin 的进程执行，供测试注入桩。
type SiteRunner func(ctx context.Context, name string, args []string, stdin []byte) (stdout []byte, stderr []byte, err error)

func defaultSiteRun(ctx context.Context, name string, args []string, stdin []byte) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// SiteClient 通过本机 exec 调插件的站点 typed 操作。
type SiteClient struct {
	base *Client // 复用 Available 与 ping（能力发现走既有无签名通道）
	run  SiteRunner
}

func NewSiteClient(opt Options) *SiteClient {
	return NewSiteClientWithRunner(opt, nil)
}

// NewSiteClientWithRunner 用注入的执行函数建站点客户端（测试与特殊通道）。
// run 为 nil 时退回默认的本机 exec。
func NewSiteClientWithRunner(opt Options, run SiteRunner) *SiteClient {
	if run == nil {
		run = defaultSiteRun
	}
	base := NewWithRunner(opt, func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		return run(ctx, name, args, nil)
	})
	return &SiteClient{base: base, run: run}
}

// Opt 暴露生效配置（默认值已补齐）。
func (c *SiteClient) Opt() Options { return c.base.Opt() }

// Available 检查解释器与 cli.py 在位。
func (c *SiteClient) Available() error { return c.base.Available() }

// secret 从插件 config.json 读取共享密钥（每次现读，密钥轮换即生效）。
func (c *SiteClient) secret() (string, error) {
	raw, err := os.ReadFile(c.base.Opt().ConfigPath)
	if err != nil {
		return "", fmt.Errorf("panelguard: read plugin config for site secret: %w", err)
	}
	var cfg struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", fmt.Errorf("panelguard: parse plugin config for site secret: %w", err)
	}
	if cfg.Secret == "" {
		return "", fmt.Errorf("panelguard: plugin config has no secret; site operations are unavailable")
	}
	return cfg.Secret, nil
}

// canonicalSiteJSON 生成与插件 canonical_payload 逐字节一致的 JSON：
// 递归键排序、紧凑分隔符、不转义 HTML 与非 ASCII。先经 any 归一，
// 保证嵌套结构体的字段也按键排序（Python sort_keys 是递归的）。
func canonicalSiteJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(norm); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// signSiteRequest 计算请求签名（消息格式与插件 sign_request 一致）。
func signSiteRequest(secret, op string, ts int64, nonce string, body any) (string, error) {
	canon, err := canonicalSiteJSON(body)
	if err != nil {
		return "", fmt.Errorf("panelguard: canonicalize site payload: %w", err)
	}
	message := op + "\n" + strconv.FormatInt(ts, 10) + "\n" + nonce + "\n" + string(canon)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// call 执行一次签名站点操作并解出信封（退出码只区分"根本没跑起来"）。
func (c *SiteClient) call(ctx context.Context, op string, body map[string]any) (*Envelope, error) {
	if err := c.Available(); err != nil {
		return nil, err
	}
	secret, err := c.secret()
	if err != nil {
		return nil, err
	}
	ts := time.Now().Unix()
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, fmt.Errorf("panelguard: generate site nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceBytes)
	signature, err := signSiteRequest(secret, op, ts, nonce, body)
	if err != nil {
		return nil, err
	}
	payload := make(map[string]any, len(body)+3)
	for k, v := range body {
		payload[k] = v
	}
	payload["ts"] = ts
	payload["nonce"] = nonce
	payload["signature"] = signature
	stdin, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("panelguard: marshal site payload: %w", err)
	}
	if len(stdin) > siteStdinLimit {
		return nil, fmt.Errorf("panelguard: site payload %d bytes exceeds the %d byte stdin limit", len(stdin), siteStdinLimit)
	}

	ctx, cancel := context.WithTimeout(ctx, c.base.Opt().Timeout)
	defer cancel()
	args := []string{filepath.Join(c.base.Opt().PluginDir, cliName), "--config", c.base.Opt().ConfigPath, "site", "--op", op}
	stdout, stderr, runErr := c.run(ctx, c.base.Opt().PythonBin, args, stdin)

	var env Envelope
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &env); err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		return nil, fmt.Errorf("panelguard: site %s produced no JSON envelope: %s", op, detail)
	}
	if !env.Status {
		return &env, &Failure{Code: env.Code(), Msg: env.Msg, Data: env.Data}
	}
	return &env, nil
}

// SiteVerifyCheck 是 site-verify / site-restore 的一条固定地址探针。
type SiteVerifyCheck struct {
	Domain            string `json:"domain"`
	Port              int    `json:"port,omitempty"`
	TLS               bool   `json:"tls,omitempty"`
	Path              string `json:"path"`
	ExpectStatus      int    `json:"expect_status,omitempty"`
	ExpectSHA256      string `json:"expect_sha256,omitempty"`
	ExpectContentType string `json:"expect_content_type,omitempty"`
	ExpectLocation    string `json:"expect_location,omitempty"`
}

// Inspect 只读核对：登记、面板行、vhost、悬置 intent、blocked 与能力。
func (c *SiteClient) Inspect(ctx context.Context, siteID string) (*Envelope, error) {
	return c.call(ctx, "site-inspect", map[string]any{"site_id": siteID})
}

// Create 登记并创建面板站点（producerBound=true 时根由 producer 服务持有）。
func (c *SiteClient) Create(ctx context.Context, siteID, domain, root string, producerBound bool, executionID, stepID string) (*Envelope, error) {
	return c.call(ctx, "site-create", map[string]any{
		"site_id": siteID, "domain": domain, "root": root, "producer_bound": producerBound,
		"execution_id": executionID, "step_id": stepID,
	})
}

// Bind 增删域名绑定。
func (c *SiteClient) Bind(ctx context.Context, siteID string, add, remove []string, executionID, stepID string) (*Envelope, error) {
	if add == nil {
		add = []string{}
	}
	if remove == nil {
		remove = []string{}
	}
	return c.call(ctx, "site-bind", map[string]any{
		"site_id": siteID, "add": add, "remove": remove,
		"execution_id": executionID, "step_id": stepID,
	})
}

// Configure 应用 typed 站点配置（index/routing/redirects/headers）。
func (c *SiteClient) Configure(ctx context.Context, siteID string, spec map[string]any, executionID, stepID string) (*Envelope, error) {
	return c.call(ctx, "site-configure", map[string]any{
		"site_id": siteID, "spec": spec,
		"execution_id": executionID, "step_id": stepID,
	})
}

// Certificate 安装证书（PEM 只经 stdin；spec 为可选的伴随站点配置）。
func (c *SiteClient) Certificate(ctx context.Context, siteID, certPEM, keyPEM string, httpToHTTPS bool, spec map[string]any, executionID, stepID string) (*Envelope, error) {
	body := map[string]any{
		"site_id": siteID, "cert_pem": certPEM, "key_pem": keyPEM, "http_to_https": httpToHTTPS,
		"execution_id": executionID, "step_id": stepID,
	}
	if spec != nil {
		body["spec"] = spec
	}
	return c.call(ctx, "site-cert", body)
}

// Verify 固定地址探针核对（无需 execution_id；ok=false 也是可信信封）。
func (c *SiteClient) Verify(ctx context.Context, siteID string, checks []SiteVerifyCheck) (*Envelope, error) {
	if checks == nil {
		checks = []SiteVerifyCheck{}
	}
	return c.call(ctx, "site-verify", map[string]any{"site_id": siteID, "checks": checks})
}

// Restore 恢复一次配置备份（可选附带恢复后探针）。
func (c *SiteClient) Restore(ctx context.Context, siteID, backupDir string, checks []SiteVerifyCheck, executionID, stepID string) (*Envelope, error) {
	body := map[string]any{
		"site_id": siteID, "backup_dir": backupDir,
		"execution_id": executionID, "step_id": stepID,
	}
	if len(checks) > 0 {
		body["checks"] = checks
	}
	return c.call(ctx, "site-restore", body)
}

// Remove 退役删除（retirement 携带退役审批证据 {execution_id, plan_digest}）。
func (c *SiteClient) Remove(ctx context.Context, siteID string, retirement map[string]any, executionID, stepID string) (*Envelope, error) {
	return c.call(ctx, "site-remove", map[string]any{
		"site_id": siteID, "retirement": retirement,
		"execution_id": executionID, "step_id": stepID,
	})
}

// SiteActionState 是能力发现里单个操作的状态。
type SiteActionState struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
}

// SiteCapabilities 是 ping 返回的版本化站点能力（data.site_capabilities）。
type SiteCapabilities struct {
	SchemaVersion  int                        `json:"schema_version"`
	Server         string                     `json:"server"`
	ApacheVersion  string                     `json:"apache_version"`
	PanelBuild     string                     `json:"panel_build"`
	PluginRevision string                     `json:"plugin_revision"`
	Actions        map[string]SiteActionState `json:"actions"`
}

// Enabled 报告某个站点操作是否被插件证明并启用。
func (caps *SiteCapabilities) Enabled(op string) bool {
	if caps == nil {
		return false
	}
	state, ok := caps.Actions[op]
	return ok && state.Enabled
}

// Capabilities 经既有 ping 通道取站点能力（未证明的能力 disabled）。
func (c *SiteClient) Capabilities(ctx context.Context) (*SiteCapabilities, error) {
	env, err := c.base.Ping(ctx)
	if err != nil {
		return nil, err
	}
	raw, ok := env.Data["site_capabilities"]
	if !ok || raw == nil {
		return nil, fmt.Errorf("panelguard: plugin did not report site capabilities (upgrade ha_service_guard)")
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("panelguard: decode site capabilities: %w", err)
	}
	var caps SiteCapabilities
	if err := json.Unmarshal(buf, &caps); err != nil {
		return nil, fmt.Errorf("panelguard: decode site capabilities: %w", err)
	}
	return &caps, nil
}

// DecodeSiteData 把信封 data 反序列化到 typed 结构（字段名与插件一致）。
func DecodeSiteData(env *Envelope, out any) error {
	raw, err := json.Marshal(env.Data)
	if err != nil {
		return fmt.Errorf("panelguard: decode site data: %w", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("panelguard: decode site data: %w", err)
	}
	return nil
}