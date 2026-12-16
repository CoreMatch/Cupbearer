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