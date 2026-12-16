package delivery

// 站点托管状态存储：<stateDir>/sites/<site-id>.json。
//
// 每份状态带 HMAC-SHA256 完整性标签（密钥首次随机生成后 0600 落盘于
// <stateDir>/sites/hmac.key）：站点状态决定"谁拥有这个公网入口"，被篡改
// 的状态可能把别人的站点判成无主——读取时校验失败必须显式报错，绝不
// 静默当作无主或未托管。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"HA-Cupbearer/internal/distribution/model"
	diststore "HA-Cupbearer/internal/distribution/store"
)

// SiteStateSchemaVersion 是站点状态文件的形状版本。
const SiteStateSchemaVersion = 1

// SiteState 是本实例对一个站点的托管登记（执行成功后落盘的事实）。
type SiteState struct {
	SchemaVersion     int       `json:"schema_version"`
	SiteID            string    `json:"site_id"`
	Manager           string    `json:"manager"`
	Server            string    `json:"server"`
	DeliveryID        string    `json:"delivery_id,omitempty"`
	PlanDigest        string    `json:"plan_digest,omitempty"`
	ContentSource     string    `json:"content_source,omitempty"`
	ProducerServiceID string    `json:"producer_service_id,omitempty"`
	ArtifactDigest    string    `json:"artifact_digest,omitempty"`
	InstallRoot       string    `json:"install_root,omitempty"`
	PrimaryDomain     string    `json:"primary_domain,omitempty"`
	Aliases           []string  `json:"aliases,omitempty"`
	TLSMode           string    `json:"tls_mode,omitempty"`
	CertRef           string    `json:"cert_ref,omitempty"`
	CertSHA256        string    `json:"cert_sha256,omitempty"`
	Routing           string    `json:"routing,omitempty"`
	SpecDigest        string    `json:"spec_digest,omitempty"`
	ProbesDigest      string    `json:"probes_digest,omitempty"`
	Generation        int64     `json:"generation"`
	LastExecutionID   string    `json:"last_execution_id,omitempty"`
	LastBackupDir     string    `json:"last_backup_dir,omitempty"`
	Retired           bool      `json:"retired,omitempty"`
	UpdatedAt         time.Time `json:"updated_at"`

	// Ownership 是所有权判定：owned（本实例创建/收养）| foreign（面板已有
	// 非本实例条目）| absent（可创建）| pending（尚未核对）。
	Ownership string `json:"ownership,omitempty"`
	PanelID   int64  `json:"panel_id,omitempty"`
	PanelName string `json:"panel_name,omitempty"`
	// State 是契约站点状态：pending | healthy | degraded | unmanaged | retired。
	State               string         `json:"state,omitempty"`
	PendingReason       string         `json:"pending_reason,omitempty"`
	PendingReasonCode   string         `json:"pending_reason_code,omitempty"`
	PendingReasonParams map[string]any `json:"pending_reason_params,omitempty"`
	// Desired 是最近一份签名交付声明的期望状态快照（只读投影同源）。
	Desired *SiteDesired `json:"desired,omitempty"`
	// Plan/Approval/Executions 复用交付的计划与执行形状（站点级计划：
	// adopt/retire/rollback/certificate 或交付混合计划的站点切片）。
	Plan       *Plan       `json:"plan,omitempty"`
	PlanOrigin string      `json:"plan_origin,omitempty"`
	Approval   Approval    `json:"approval"`
	Executions []Execution `json:"executions,omitempty"`
	// Releases 是 grail 来源的不可变发布目录清单（保留最近两个已验证版本）。
	Releases          []SiteRelease `json:"releases,omitempty"`
	RollbackCandidate string        `json:"rollback_candidate,omitempty"`
	// CreationIntent 在调用插件创建之前持久化：崩溃/超时后据此只读回查，
	// 绝不盲目重建（同名可能已被面板实际创建）。
	CreationIntent *SiteCreationIntent `json:"creation_intent,omitempty"`
	// ServedRoot 是执行期核实过的服务根目录（grail=<base>/current，
	// producer=producer 输出目录）。终验的文件摘要据此解析。
	ServedRoot string `json:"served_root,omitempty"`
	// ActivationIntent 在 current 指针改名之前持久化（old/candidate）：
	// 终验失败或崩溃后据此把指针恢复回旧发布，绝不凭空猜测。
	ActivationIntent *SiteActivationIntent `json:"activation_intent,omitempty"`
	// PendingBackupDir 是本次执行里 configure 刚产生的配置备份（终验
	// 失败恢复用它；LastBackupDir 可能是历史备份，不能拿来盲目回滚）。
	PendingBackupDir string `json:"pending_backup_dir,omitempty"`
	// Observed 是最近一次 site-inspect 的事实投影。
	Observed *SiteObserved `json:"observed,omitempty"`
	// TLS 公开元数据（绝不存私钥）：指纹之外补充颁发者/有效期/SAN。
	CertIssuer     string     `json:"cert_issuer,omitempty"`
	CertSubject    string     `json:"cert_subject,omitempty"`
	CertNames      []string   `json:"cert_names,omitempty"`
	CertNotBefore  *time.Time `json:"cert_not_before,omitempty"`
	CertNotAfter   *time.Time `json:"cert_not_after,omitempty"`
	RedirectHTTPS  bool       `json:"redirect_https,omitempty"`
	LastVerifiedAt *time.Time `json:"last_verified_at,omitempty"`
}

// SiteDesired 是契约 DeploySiteDesired（期望状态投影，字段名不得改动）。
type SiteDesired struct {
	Routing   string          `json:"routing"`
	Index     string          `json:"index"`
	Redirects []SiteRedirect  `json:"redirects"`
	Probes    []SiteProbeView `json:"probes"`
	DependsOn []string        `json:"depends_on"`
	TLS       SiteTLSIntent   `json:"tls"`
	Intent    string          `json:"intent"`
}

// SiteRedirect 是契约里的一条显式重定向。
type SiteRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

// SiteProbeView 是契约里的一条探测声明。
type SiteProbeView struct {
	Path   string `json:"path"`
	Status int    `json:"status"`
	File   string `json:"file,omitempty"`
}

// SiteTLSIntent 是契约里的 TLS 期望（mode: http|existing|uploaded）。
type SiteTLSIntent struct {
	Mode          string `json:"mode"`
	CertRef       string `json:"cert_ref,omitempty"`
	RedirectHTTPS bool   `json:"redirect_https,omitempty"`
}

// SiteObserved 是契约 DeploySiteObserved（只填核实过的事实）。
type SiteObserved struct {
	PanelID          int64    `json:"panel_id,omitempty"`
	Domains          []string `json:"domains,omitempty"`
	Root             string   `json:"root,omitempty"`
	RunPath          string   `json:"run_path,omitempty"`
	Handlers         []string `json:"handlers,omitempty"`
	OverridesAllowed bool     `json:"overrides_allowed"`
	RedirectHTTPS    bool     `json:"redirect_https"`
	TLSFingerprint   string   `json:"tls_fingerprint,omitempty"`
}

// SiteRelease 是契约 DeploySiteRelease：一个不可变发布目录。
type SiteRelease struct {
	Digest     string    `json:"digest"`
	VerifiedAt time.Time `json:"verified_at"`
	Active     bool      `json:"active"`
	SizeBytes  int64     `json:"size_bytes,omitempty"`
}

// SiteCreationIntent 是创建前持久化的意图（恢复回查的唯一依据）。
type SiteCreationIntent struct {
	Domain        string    `json:"domain"`
	Root          string    `json:"root"`
	ProducerBound bool      `json:"producer_bound"`
	ExecutionID   string    `json:"execution_id"`
	StepID        string    `json:"step_id"`
	StartedAt     time.Time `json:"started_at"`
}

// SiteActivationIntent 是 current 指针切换前持久化的意图（恢复的唯一依据）。
type SiteActivationIntent struct {
	OldDigest   string    `json:"old_digest,omitempty"`
	NewDigest   string    `json:"new_digest"`
	ExecutionID string    `json:"execution_id"`
	StepID      string    `json:"step_id"`
	StartedAt   time.Time `json:"started_at"`
}

// desiredFromSite 把签名交付里的站点声明快照成期望投影。
func desiredFromSite(site model.DeliverySite) *SiteDesired {
	d := &SiteDesired{
		Routing:   site.Desired.Routing,
		Index:     site.Desired.Index,
		Redirects: make([]SiteRedirect, 0, len(site.Desired.Redirects)),
		Probes:    make([]SiteProbeView, 0, len(site.Desired.Probes)),
		DependsOn: append([]string{}, site.Desired.DependsOn...),
		TLS: SiteTLSIntent{
			Mode:          site.Binding.TLS.Mode,
			CertRef:       site.Binding.TLS.CertRef,
			RedirectHTTPS: site.Binding.TLS.RedirectHTTPS,
		},
		Intent: site.Binding.Intent,
	}
	for _, r := range site.Desired.Redirects {
		d.Redirects = append(d.Redirects, SiteRedirect{From: r.From, To: r.To, Status: r.Status})
	}
	for _, p := range site.Desired.Probes {
		d.Probes = append(d.Probes, SiteProbeView{Path: p.Path, Status: p.Status, File: p.File})
	}
	return d
}

// siteStateFile 是落盘信封：payload 的 base64 原文 + 完整性标签。
// 用 base64 而不是内嵌 JSON：外层 MarshalIndent 会重排/转义内嵌原文，
// 签名必须覆盖与写入时逐字节一致的负载。
type siteStateFile struct {
	Payload string `json:"payload"`
	MAC     string `json:"mac"`
}

// SiteStore 持久化站点托管状态（HMAC 完整性 + 原子改名）。
type SiteStore struct {
	dir    string
	secret []byte
}

// NewSiteStore 构造站点存储；密钥取自 <dir>/hmac.key，不存在则随机生成
// 并以 0600 落盘（重启后复用，绝不静默换钥——换钥等于丢掉全部托管登记）。
func NewSiteStore(dir string) (*SiteStore, error) {
	keyPath := filepath.Join(dir, "hmac.key")
	secret, err := os.ReadFile(keyPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read site state key: %w", err)
		}
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("generate site state key: %w", err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(keyPath, secret, 0o600); err != nil {
			return nil, fmt.Errorf("persist site state key: %w", err)
		}
	}
	if len(secret) == 0 {
		return nil, fmt.Errorf("site state key %s is empty", keyPath)
	}
	return &SiteStore{dir: dir, secret: secret}, nil
}

func (s *SiteStore) path(siteID string) string {
	return filepath.Join(s.dir, siteID+".json")
}

func (s *SiteStore) mac(payload []byte) string {
	m := hmac.New(sha256.New, s.secret)
	m.Write(payload)
	return hex.EncodeToString(m.Sum(nil))
}

// Load 读取一个站点的托管状态；不存在返回 (nil, nil)。完整性校验失败
// 显式报错（被篡改的状态不可信，也不能当作"未托管"）。
func (s *SiteStore) Load(siteID string) (*SiteState, error) {
	if !diststore.DeliveryIDRe.MatchString(siteID) {
		return nil, fmt.Errorf("malformed site id %q", siteID)
	}
	var file siteStateFile
	if err := readJSON(s.path(siteID), &file); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	payload, err := base64.StdEncoding.DecodeString(file.Payload)
	if err != nil {
		return nil, fmt.Errorf("parse site state %s: %w", siteID, err)
	}
	want, err := hex.DecodeString(file.MAC)
	m := hmac.New(sha256.New, s.secret)
	m.Write(payload)
	if err != nil || !hmac.Equal(want, m.Sum(nil)) {
		return nil, fmt.Errorf("site state %s failed integrity check (tampered or key mismatch)", siteID)
	}
	var st SiteState
	if err := json.Unmarshal(payload, &st); err != nil {
		return nil, fmt.Errorf("parse site state %s: %w", siteID, err)
	}
	if st.SiteID != siteID {
		return nil, fmt.Errorf("site state %s carries mismatched site_id %q", siteID, st.SiteID)
	}
	return &st, nil
}

// Save 原子写入站点状态（先算 HMAC 再落盘）。
func (s *SiteStore) Save(st *SiteState) error {
	if st == nil || !diststore.DeliveryIDRe.MatchString(st.SiteID) {
		return fmt.Errorf("malformed site state")
	}
	st.SchemaVersion = SiteStateSchemaVersion
	payload, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeJSON(s.path(st.SiteID), siteStateFile{
		Payload: base64.StdEncoding.EncodeToString(payload),
		MAC:     s.mac(payload),
	})
}

// List 返回全部站点状态，按 site_id 排序（确定性输出）。
func (s *SiteStore) List() ([]*SiteState, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*SiteState
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		st, err := s.Load(e.Name()[:len(e.Name())-len(".json")])
		if err != nil {
			return nil, fmt.Errorf("load site state %s: %w", e.Name(), err)
		}
		if st != nil {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SiteID < out[j].SiteID })
	return out, nil
}
