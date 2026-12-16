// Package model 定义 Grail 的全部线上结构（契约形状见
// MC-Contract docs/api/openapi/grail.yaml）。
//
// 规范化约定：所有被签名的负载（payload）都通过固定结构体的
// encoding/json 序列化产生——Go 对 struct 按字段声明顺序、对 map 按
// 键排序输出，序列化结果确定，签名即对该字节序列计算。
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// Signature 是对负载规范化 JSON 的 Ed25519 签名。
type Signature struct {
	KeyID string `json:"key_id"`
	Alg   string `json:"alg"` // 恒为 ed25519
	Value string `json:"value"`
}

// Envelope 是一份被签名的文档：payload 是被签名的规范化 JSON 原文，
// 验签方必须且只能使用这里的字节验签，不得重新序列化。
type Envelope struct {
	Payload   json.RawMessage `json:"payload"`
	Signature Signature       `json:"signature"`
}

// KeyEntry 是密钥环中的一把公钥。
type KeyEntry struct {
	KeyID     string `json:"key_id"`
	Alg       string `json:"alg"`
	PublicKey string `json:"public_key"`
	Created   string `json:"created"`
}

// KeyringPayload 是根密钥签署的密钥环负载：
// 单调序号 + 根公钥 + 项目→公钥映射（D9：每项目一把独立密钥）。
type KeyringPayload struct {
	Seq       int64               `json:"seq"`
	UpdatedAt string              `json:"updated_at"`
	Root      KeyEntry            `json:"root"`
	Projects  map[string]KeyEntry `json:"projects"`
}

// StateEntry 记录一次 yank（撤销）。
type StateEntry struct {
	Project string `json:"project"`
	Channel string `json:"channel"`
	Version string `json:"version"`
	At      string `json:"at"`
	Reason  string `json:"reason,omitempty"`
}

// GraceEntry 记录一个进入宽限期的版本（D15）。
type GraceEntry struct {
	Project  string `json:"project"`
	Channel  string `json:"channel"`
	Version  string `json:"version"`
	At       string `json:"at"`
	RemoveAt string `json:"remove_at"`
}

// StatesPayload 是根密钥签署的选择状态负载：
// yank 列表 + 宽限期列表，随同步分发（镜像据此跳过/标记版本）。
type StatesPayload struct {
	Seq       int64        `json:"seq"`
	UpdatedAt string       `json:"updated_at"`
	Yanked    []StateEntry `json:"yanked"`
	Grace     []GraceEntry `json:"grace"`
}

// Resource 是一个可交付文件。消费方只见一个 URL（规范 URL）；
// 字节实际在哪一层是该节点的内部事务（D10）。
type Resource struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"` // sha256:<64hex>
	Size     int64  `json:"size"`
	URL      string `json:"url"` // 本节点上的规范 URL 路径
}

// DerivedFrom 是血缘指针：本版本从哪个 candidate 版本的反馈/修正中重建而来。
type DerivedFrom struct {
	Channel string `json:"channel"`
	Version string `json:"version"`
	Digest  string `json:"digest,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Provenance 是血缘记录，随版本清单一起被签名。
// SameContent 为显式声明（默认 false）：本版本与来源 candidate 字节相同
// （D8 边缘情况，需显式开启）。
type Provenance struct {
	Builder     string       `json:"builder,omitempty"`
	Commit      string       `json:"commit,omitempty"`
	BuiltAt     string       `json:"built_at,omitempty"`
	SameContent bool         `json:"same_content"`
	DerivedFrom *DerivedFrom `json:"derived_from,omitempty"`
}

// VersionManifest 是发布版本的签名负载（项目密钥签署）。
// 注意：版本号是不透明标识符（D6），任何解析/选择逻辑不得解读其数字。
type VersionManifest struct {
	Project     string     `json:"project"`
	Channel     string     `json:"channel"`
	Version     string     `json:"version"`
	Seq         int64      `json:"seq"` // 渠道内发布序号（排序与 latest 的唯一依据）
	Platforms   []string   `json:"platforms"`
	Resources   []Resource `json:"resources"`
	Provenance  Provenance `json:"provenance"`
	PublishedAt string     `json:"published_at"`
}

// VersionRef 唯一标识一个版本。
type VersionRef struct {
	Project string `json:"project"`
	Channel string `json:"channel"`
	Version string `json:"version"`
}

// GraceInfo 是解析响应中的宽限期标记。
type GraceInfo struct {
	RemoveAt string `json:"remove_at"`
}

// ServingNode 是服务节点自报家门块：仅用于排障，不参与签名，
// 下游不得将其作为信任输入。
type ServingNode struct {
	Tier      int   `json:"tier"`
	Offline   bool  `json:"offline"`
	StatesSeq int64 `json:"states_seq"`
	Stale     bool  `json:"stale"`
}

// ResolveResponse 是解析结果：签名清单字段 + 选择性标记 + 服务节点块。
type ResolveResponse struct {
	Project      string      `json:"project"`
	Channel      string      `json:"channel"`
	Version      string      `json:"version"`
	Seq          int64       `json:"seq"`
	Yanked       bool        `json:"yanked"`
	Grace        *GraceInfo  `json:"grace"`
	ResolvedFrom string      `json:"resolved_from"` // latest | pinned
	Platforms    []string    `json:"platforms"`
	Resources    []Resource  `json:"resources"`
	Provenance   Provenance  `json:"provenance"`
	Signature    Signature   `json:"signature"`
	ServingNode  ServingNode `json:"serving_node"`
}

// SyncChanges 是镜像同步的增量批次（只拉不推，D11）。
// Keyring/States 为当前值（有变化时携带）；Manifests 是 since 之后的
// 发布；Deliveries 是 since 之后的交付记录（根密钥签署；旧上游不带此
// 字段，镜像必须容忍缺失）；Removed 是物理移除通知。
type SyncChanges struct {
	Cursor     string       `json:"cursor"`
	Tier       int          `json:"tier"`
	Keyring    *Envelope    `json:"keyring,omitempty"`
	States     *Envelope    `json:"states,omitempty"`
	Manifests  []Envelope   `json:"manifests"`
	Deliveries []Envelope   `json:"deliveries,omitempty"`
	Removed    []VersionRef `json:"removed,omitempty"`
}

// PublishResource 是发布请求中的单个资源。
// Digest 必填；字节要么已上传至 blob 库，要么给出 ExternalURL 由原站
// 按兜底限制尝试摄取（失败则降级为 302 外部地址）。
type PublishResource struct {
	Name        string `json:"name"`
	Platform    string `json:"platform"`
	Digest      string `json:"digest"`
	Size        int64  `json:"size"`
	ExternalURL string `json:"external_url,omitempty"`
}

// PublishRequest 是发布版本的请求体。
type PublishRequest struct {
	Version    string            `json:"version"`
	Resources  []PublishResource `json:"resources"`
	Provenance Provenance        `json:"provenance"`
}

// RegisterNodeRequest 登记一个下游节点身份（D12：镜像同步必须节点身份）。
type RegisterNodeRequest struct {
	Name     string   `json:"name"`
	Channels []string `json:"channels,omitempty"` // 空 = 全部渠道
}

// RegisterNodeResponse 返回节点身份；私钥只在此响应中出现一次。
type RegisterNodeResponse struct {
	NodeID     string   `json:"node_id"`
	PublicKey  string   `json:"public_key"`
	PrivateKey string   `json:"private_key"`
	Channels   []string `json:"channels"`
}

// NodeInfo 是节点身份的公开视图（仅公钥与渠道权限）。
// 撤销采用墓碑记法：记录保留但凭据失效（grail.yaml 的 NodeInfo 形状
// 不变——新增字段全部可省略，旧消费者读不到即为未撤销/未观测）。
type NodeInfo struct {
	NodeID    string   `json:"node_id"`
	PublicKey string   `json:"public_key"`
	Channels  []string `json:"channels"`
	Created   string   `json:"created"`

	Revoked         bool   `json:"revoked,omitempty"`
	RevokedAt       string `json:"revoked_at,omitempty"`
	LastPullAt      string `json:"last_pull_at,omitempty"`
	LastPullOutcome string `json:"last_pull_outcome,omitempty"`
	LastPullAddress string `json:"last_pull_address,omitempty"`
}

// DeliveryManifest 是交付版本（交付记录）的签名负载，由原站根密钥签署：
// 原站分配 seq 与 issuer，其余字段由提交方给出。镜像与部署实例用本地
// 钉住的根公钥验签，不引入项目密钥，也不重签。
// 这是跨仓契约形状（MC-Contract grail.yaml 0.3.0），字段名不得改动。
type DeliveryManifest struct {
	DeliveryID  string              `json:"delivery_id"`
	Seq         int64               `json:"seq"`    // 原站分配的单调序号
	Issuer      string              `json:"issuer"` // 提交它的发布令牌名
	IssuedAt    string              `json:"issued_at"`
	Environment string              `json:"environment"`
	// SchemaVersion 声明清单形状（grail.yaml 0.6.0）：缺省/1 = 旧的服务
	// 交付形状（字节级不变，不得携带 sites）；2 = 可携带 sites[]，允许
	// sites-only 交付。其它值一律拒收（dist_delivery_schema_unsupported）。
	SchemaVersion int                 `json:"schema_version,omitempty"`
	EnvManifest   DeliveryEnvManifest `json:"env_manifest"`
	Services      []DeliveryService   `json:"services"`
	// Sites 是本次交付携带的静态站点（schema_version 2 起；omitempty 保证
	// 旧负载的签名字节与 0.5.0 完全一致，参照 Artifacts 的 additive 先例）。
	Sites       []DeliverySite    `json:"sites,omitempty"`
	Migrations  []MigrationIntent `json:"migrations"`
	Constraints DeployConstraints `json:"constraints"`
}

// EffectiveSchemaVersion 返回生效的清单形状版本：缺省（0）按 1 处理。
func (m DeliveryManifest) EffectiveSchemaVersion() int {
	if m.SchemaVersion == 0 {
		return 1
	}
	return m.SchemaVersion
}

// ContentDigest 返回调用方内容的摘要：剔除原站分配的 seq 与 issuer 后
// 对规范化 JSON 取 sha256。幂等重试与冲突判定都基于它——镜像侧由解析出
// 的清单复算，结果与原站一致（两侧都走本结构体的确定性序列化）。
func (m DeliveryManifest) ContentDigest() (string, error) {
	m.Seq = 0
	m.Issuer = ""
	raw, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal delivery manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// SubmitDeliveryRequest 是提交交付记录的请求体：与 DeliveryManifest 同构，
// 少了服务端分配的 seq 与 issuer。
type SubmitDeliveryRequest struct {
	DeliveryID    string              `json:"delivery_id"`
	IssuedAt      string              `json:"issued_at"`
	Environment   string              `json:"environment"`
	SchemaVersion int                 `json:"schema_version,omitempty"`
	EnvManifest   DeliveryEnvManifest `json:"env_manifest"`
	Services      []DeliveryService   `json:"services"`
	Sites         []DeliverySite      `json:"sites,omitempty"`
	Migrations    []MigrationIntent   `json:"migrations"`
	Constraints   DeployConstraints   `json:"constraints"`
}

// Manifest 把请求体补成完整清单（seq 与 issuer 由原站另行填入）。
// 空数组一律落成 [] 而不是 null：签名负载的形状对下游是契约。
func (r SubmitDeliveryRequest) Manifest() DeliveryManifest {
	migrations := r.Migrations
	if migrations == nil {
		migrations = []MigrationIntent{}
	}
	return DeliveryManifest{
		DeliveryID:    r.DeliveryID,
		IssuedAt:      r.IssuedAt,
		Environment:   r.Environment,
		SchemaVersion: r.SchemaVersion,
		EnvManifest:   r.EnvManifest,
		Services:      r.Services,
		Sites:         r.Sites,
		Migrations:    migrations,
		Constraints:   r.Constraints,
	}
}

// DeliveryEnvManifest 是本次交付所依据的环境清单。
type DeliveryEnvManifest struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Digest   string `json:"digest"` // sha256:<64hex>
	// Sites 是环境侧已解析的站点绑定（grail.yaml 0.6.0，每个交付站点一条；
	// 旧环境清单不带此字段，镜像与部署实例必须容忍缺失）。
	Sites []DeliverySiteBinding `json:"sites,omitempty"`
}

// DeliverySite 是交付携带的一个静态站点（grail.yaml 0.6.0）。站点与服务
// 共享 service_id 命名空间：grail 源钉住一个 static 平台产物，producer 源
// 指名同交付 services[] 里的生产者服务、绝不携带产物坐标。
type DeliverySite struct {
	ServiceID         string             `json:"service_id"`
	ContentSource     string             `json:"content_source"` // grail | producer
	GitRepo           string             `json:"git_repo,omitempty"`
	Commit            string             `json:"commit,omitempty"`
	ProducerServiceID string              `json:"producer_service_id,omitempty"`
	Artifact          *DeliveryArtifact   `json:"artifact,omitempty"`
	Desired           DeliverySiteDesired `json:"desired"`
	Binding           DeliverySiteBinding `json:"binding"`
}

// DeliverySiteDesired 是站点期望的托管形态（路由/索引/跳转/探针/依赖）。
type DeliverySiteDesired struct {
	Routing   string               `json:"routing"` // static | spa
	Index     string               `json:"index"`
	Redirects []DeliverySiteRedirect `json:"redirects,omitempty"`
	Probes    []DeliverySiteProbe  `json:"probes"`
	DependsOn []string             `json:"depends_on,omitempty"` // 同交付的 service/site id
}

// DeliverySiteRedirect 是一条本地路径跳转（from/to 只允许站内路径）。
type DeliverySiteRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"` // 301 | 302 | 307 | 308
}

// DeliverySiteProbe 是站点的一个验收探针。
type DeliverySiteProbe struct {
	Path   string `json:"path"`
	Status int    `json:"status"`
	File   string `json:"file,omitempty"`
}

// DeliverySiteBinding 是环境清单解析出的站点绑定（目标身份）。
type DeliverySiteBinding struct {
	ServiceID     string         `json:"service_id"`
	Manager       string         `json:"manager"` // aapanel | bt
	Server        string         `json:"server"`  // apache
	InstallRoot   string         `json:"install_root,omitempty"`
	PrimaryDomain string         `json:"primary_domain"`
	Aliases       []string       `json:"aliases,omitempty"`
	TLS           DeliverySiteTLS `json:"tls"`
	Intent        string         `json:"intent"` // present | retire
}

// DeliverySiteTLS 是站点的证书形态：http 明文 / existing 沿用既有 /
// uploaded 由 operator 经独立证书接口上传（绝不进签名清单）。
type DeliverySiteTLS struct {
	Mode          string `json:"mode"` // http | existing | uploaded
	CertRef       string `json:"cert_ref,omitempty"`
	RedirectHTTPS bool   `json:"redirect_https"`
}

var siteDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// localSitePath 报告 p 是否为站内本地路径（跳转与探针只允许这种形状）。
func localSitePath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.Contains(p, "://")
}

// ValidateSiteTargets 校验 schema 2 交付的站点目标（grail.yaml 0.6.0）：
// services+sites 共享命名空间唯一、内容源与产物配对、desired 形状、绑定
// 解析（env_manifest.sites 恰有一条同 id 条目且逐字一致）、依赖存在且无环。
// 失败返回肇事 site id 与原因（dist_delivery_sites_invalid 的 params）。
func ValidateSiteTargets(services []DeliveryService, sites []DeliverySite, env DeliveryEnvManifest) (siteID, reason string, ok bool) {
	all := make(map[string]bool, len(services)+len(sites))
	serviceIDs := make(map[string]bool, len(services))
	adj := make(map[string][]string, len(services)+len(sites))
	for _, svc := range services {
		if all[svc.ServiceID] {
			return svc.ServiceID, "duplicate id in services+sites namespace", false
		}
		all[svc.ServiceID] = true
		serviceIDs[svc.ServiceID] = true
		adj[svc.ServiceID] = svc.Desired.DependsOn
	}
	for _, site := range sites {
		id := site.ServiceID
		if id == "" {
			return "", "site without service_id", false
		}
		if all[id] {
			return id, "duplicate id in services+sites namespace", false
		}
		all[id] = true
		adj[id] = site.Desired.DependsOn

		switch site.ContentSource {
		case "grail":
			if site.ProducerServiceID != "" {
				return id, "grail site must not name a producer_service_id", false
			}
			a := site.Artifact
			if a == nil || a.Project == "" || a.Channel == "" || a.Version == "" || a.Resource == "" {
				return id, "grail site requires artifact coordinates", false
			}
			if a.Platform != "static" {
				return id, "grail site artifact platform must be static", false
			}
			if !siteDigestRe.MatchString(a.Digest) {
				return id, "grail site artifact digest is not sha256:<64hex>", false
			}
		case "producer":
			if site.Artifact != nil {
				return id, "producer site must not carry artifact coordinates", false
			}
			if site.GitRepo != "" || site.Commit != "" {
				return id, "producer site must not carry git_repo/commit", false
			}
			if !serviceIDs[site.ProducerServiceID] {
				return id, "producer_service_id names no services[] member", false
			}
		default:
			return id, "content_source must be grail or producer", false
		}

		d := site.Desired
		if d.Routing != "static" && d.Routing != "spa" {
			return id, "desired.routing must be static or spa", false
		}
		if d.Index == "" {
			return id, "desired.index is required", false
		}
		if d.Probes == nil {
			return id, "desired.probes is required", false
		}
		for _, p := range d.Probes {
			if !localSitePath(p.Path) || p.Status < 100 || p.Status > 599 {
				return id, "desired.probes entry must be a local path with a valid status", false
			}
		}
		for _, r := range d.Redirects {
			if !localSitePath(r.From) || !localSitePath(r.To) {
				return id, "desired.redirects from/to must be local paths", false
			}
			switch r.Status {
			case 301, 302, 307, 308:
			default:
				return id, "desired.redirects status must be 301/302/307/308", false
			}
		}

		b := site.Binding
		if b.ServiceID != id {
			return id, "binding.service_id must equal the site service_id", false
		}
		if b.Manager != "aapanel" && b.Manager != "bt" {
			return id, "binding.manager must be aapanel or bt", false
		}
		if b.Server != "apache" {
			return id, "binding.server must be apache", false
		}
		if b.PrimaryDomain == "" {
			return id, "binding.primary_domain is required", false
		}
		switch b.TLS.Mode {
		case "http":
			if b.TLS.RedirectHTTPS {
				return id, "tls.redirect_https must be false in http mode", false
			}
		case "existing", "uploaded":
		default:
			return id, "binding.tls.mode must be http/existing/uploaded", false
		}
		if b.Intent != "present" && b.Intent != "retire" {
			return id, "binding.intent must be present or retire", false
		}
		if site.ContentSource == "grail" && b.InstallRoot == "" {
			return id, "grail site binding requires install_root", false
		}
		if site.ContentSource == "producer" && b.InstallRoot != "" {
			return id, "producer site binding must not declare an independent install_root", false
		}

		matches := 0
		var entry DeliverySiteBinding
		for _, eb := range env.Sites {
			if eb.ServiceID == id {
				matches++
				entry = eb
			}
		}
		if matches == 0 {
			return id, "no env_manifest.sites binding for this site", false
		}
		if matches > 1 {
			return id, "ambiguous env_manifest.sites binding for this site", false
		}
		if !reflect.DeepEqual(b, entry) {
			return id, "binding differs from the resolved env_manifest.sites entry", false
		}
	}

	// 依赖必须指名同交付目标，且整图无环（服务与站点一起判）。
	for id, deps := range adj {
		for _, dep := range deps {
			if !all[dep] {
				return id, "depends_on names an unknown target: " + dep, false
			}
		}
	}
	color := make(map[string]int, len(adj)) // 0 未访问 / 1 在栈 / 2 完成
	var visit func(string) bool
	visit = func(id string) bool {
		switch color[id] {
		case 1:
			return false
		case 2:
			return true
		}
		color[id] = 1
		for _, dep := range adj[id] {
			if !visit(dep) {
				return false
			}
		}
		color[id] = 2
		return true
	}
	for id := range adj {
		if !visit(id) {
			return id, "dependency cycle across services+sites", false
		}
	}
	return "", "", true
}

// DeliveryService 是交付携带的一个服务。
type DeliveryService struct {
	ServiceID string           `json:"service_id"` // 稳定服务 id（非仓库名、非面板显示名）
	GitRepo   string           `json:"git_repo"`
	PanelName string           `json:"panel_name"`
	Commit    string           `json:"commit"`
	Artifact  DeliveryArtifact `json:"artifact"`
	// Artifacts 按声明顺序给出该服务交付的全部产物（grail.yaml 0.4.0）：可执行
	// 产物 + 随同一服务交付的附属产物，首个逐字镜像单数 Artifact。只有多产物服务
	// 才出现该数组，因此单产物清单的字节与推导出的 delivery_id 与 0.3.0 一致。
	Artifacts []DeliveryArtifact   `json:"artifacts,omitempty"`
	Desired   DeliveryDesiredState `json:"desired"`
}

// ArtifactRefs 返回该服务在册的全部产物引用（grail.yaml 0.4.0）：声明
// artifacts[] 时按声明顺序返回其条目，否则返回单数 Artifact 的单元素切片。
// 消费方据此遍历产物，无需再区分两种清单形状。
func (s DeliveryService) ArtifactRefs() []DeliveryArtifact {
	if len(s.Artifacts) > 0 {
		return s.Artifacts
	}
	return []DeliveryArtifact{s.Artifact}
}

// DeliveryArtifact 是该服务交付所钉住的产物。
type DeliveryArtifact struct {
	Project  string `json:"project"`
	Channel  string `json:"channel"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	Resource string `json:"resource"`
	Digest   string `json:"digest"` // sha256:<64hex>
	Size     int64  `json:"size"`
}

// DeliveryDesiredState 是交付希望该服务最终所处的状态。
type DeliveryDesiredState struct {
	Manager     string         `json:"manager"` // tinyvisor | aapanel
	InstallRoot string         `json:"install_root"`
	WorkDir     string         `json:"work_dir"`
	BinaryName  string         `json:"binary_name"`
	Ports       []DeliveryPort `json:"ports,omitempty"`
	Domains     []string       `json:"domains,omitempty"`
	DependsOn   []string       `json:"depends_on,omitempty"` // service_id 列表
	Health      DeliveryHealth `json:"health"`
	ConfigRefs  []string       `json:"config_refs,omitempty"`
}

// DeliveryPort 是一个命名端口。
type DeliveryPort struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// DeliveryHealth 是该服务的健康判定。
type DeliveryHealth struct {
	Kind         string `json:"kind"` // http | tcp
	Target       string `json:"target"`
	ExpectStatus int    `json:"expect_status"`
}

// MigrationIntent 是交付隐含的一次数据/拓扑迁移声明。
type MigrationIntent struct {
	Kind          string   `json:"kind"` // rename | split | merge | retire
	From          []string `json:"from,omitempty"`
	To            []string `json:"to,omitempty"`
	Preconditions []string `json:"preconditions,omitempty"`
	Cutover       []string `json:"cutover,omitempty"`
	RetireWhen    string   `json:"retire_when"`
	DataHandling  string   `json:"data_handling"`
	Recovery      string   `json:"recovery"`
}

// DeployConstraints 是交付对执行方提出的约束。
type DeployConstraints struct {
	Baseline             string   `json:"baseline"`
	ChangeScope          []string `json:"change_scope,omitempty"`          // binary | topology | data
	RequiredCapabilities []string `json:"required_capabilities,omitempty"` // read|create|modify|stop|start|retire|recover
	Verification         []string `json:"verification,omitempty"`
	ApprovalRequired     bool     `json:"approval_required"`
}

// VersionState 是版本的选择状态（本地元数据，不进签名负载；
// yank 与宽限的正交语义见设计稿第 11 节）。
type VersionState struct {
	Yanked   bool   `json:"yanked"`
	YankAt   string `json:"yank_at,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Grace    bool   `json:"grace"`
	GraceAt  string `json:"grace_at,omitempty"`
	RemoveAt string `json:"remove_at,omitempty"`
}

// Selectable 报告版本是否进入 latest 选择：
// 被 yank 或处于宽限期的版本一律跳过（设计稿 10.1）。
func (st VersionState) Selectable() bool {
	return !st.Yanked && !st.Grace
}
