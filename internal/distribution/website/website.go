// Package website 渲染公开镜像目录站（规格 §3）：项目索引 → 项目版本页 →
// 版本资产表，外加节点状态页与下游接入页。
//
// 这是一个匿名、无会话、无凭据的文档面：正文是 text/html，不套
// `{success,message,data}` 包络，页面里不出现令牌、私钥或宿主路径。
// 目录数据由宿主节点（原站或镜像）以 Snapshot 的形式提供，本包只做
// 渲染与路由，因此同一套页面契约在两种角色下形状一致——页面上看不出
// 本节点是原站还是下游。
package website

import "time"

// Site 是本节点的公开暴露设置。
type Site struct {
	Enabled    bool   // 独立开关：关掉即整站 404
	Exposure   string // full | upstream | limited
	NodeName   string
	Role       string // origin | mirror
	CacheBound int    // 缓存上界（秒）：既是 Cache-Control，也是快照复用窗口
	// AnonymousReads 是本节点是否开放匿名取件（node.public）。站点开关与它
	// 彼此独立：私有节点即使开了站点，链接也不会对匿名访客给出字节，
	// 因此页面必须据此决定是否把条目渲染成可下载链接。
	AnonymousReads bool
}

// File 是版本上的一个可下载文件。
type File struct {
	Platform string
	Name     string
	Digest   string
	Size     int64
	URL      string // 本节点规范取件路径
	Local    bool   // 字节是否已在本节点（否则标注为上游/外部兜底）
	External string // 外部兜底地址（可为空）
}

// Entry 是目录中的一个版本。
type Entry struct {
	Project     string
	Channel     string
	Version     string
	Seq         int64
	PublishedAt string
	Notes       string
	Yanked      bool
	Deprecated  bool
	RemoveAt    string // 宽限期到期时间（空 = 不在宽限期）
	Files       []File
}

// Channel 是项目下同一渠道的版本列表（新在前，有界）。
type Channel struct {
	Name     string
	Latest   string
	Versions []Entry
}

// Project 是项目索引里的一行。
//
// Withdrawn 存放已撤销（yanked）的版本：它们不出现在 Channels 的列表里
// （规格 §3「排除已撤回项，但详情页仍可达」），但版本详情页必须还能直达，
// 否则既有链接就变成无法解释的 404。
type Project struct {
	Name        string
	Description string
	Channels    []Channel
	Withdrawn   []Entry
	Count       int
}

// Status 是状态页要展示的节点事实。
type Status struct {
	Freshness       string // never | current | stale | partial
	FreshnessDetail string
	UpstreamBaseURL string
	UpstreamKnown   bool
	LastSyncAt      string
	LastSyncState   string // succeeded | partial | failed | running
	LastSyncOutcome string // 最近一轮运行的结果归类
	LatestPublished string // 原站角色下公布的最近发布时间
	SyncIntervalSec int
	Projects        int
	Versions        int
	Blobs           int
	BytesUsed       int64
	DiskBudgetBytes int64
	NodeTier        int
	ActiveRuns      int
	RecentFailures  []Failure
	CacheBoundSec   int
}

// Failure 是状态页上的一条未决失败。
type Failure struct {
	Project string
	Channel string
	Version string
	Detail  string
	Class   string
}

// Setup 是下游接入页要公布的公开事实（不含任何密钥）。
type Setup struct {
	AcceptsRegistrations bool
	DistributionBaseURL  string
	Channels             []string
	MinPollIntervalSec   int
	RootKeyID            string
	RootKeyFingerprint   string
	VerifyHint           string
}

// Snapshot 是一次页面渲染所需的全部数据。
type Snapshot struct {
	Site        Site
	Projects    []Project
	Status      Status
	Setup       Setup
	GeneratedAt time.Time
}

// MaxVersionsPerPage 是单个渠道在页面上列出的版本上限（有界资源占用）。
const MaxVersionsPerPage = 50

// Provider 由宿主节点实现。
//
// SiteSummary 是便宜的配置视图（开关/暴露模式/节点名/角色），用于在
// 站点关闭时立刻给出 404 而不扫描目录；CatalogSnapshot 返回已按暴露
// 模式过滤过的完整目录（"哪些版本可公开"取决于本节点的订阅与渠道策略，
// 过滤放在宿主侧，本包只把拿不到的东西渲染成明确的状态）。
type Provider interface {
	SiteSummary() Site
	CatalogSnapshot() (*Snapshot, error)
}

// project 按名查找（已过滤后的视图）。
func (s *Snapshot) project(name string) *Project {
	for i := range s.Projects {
		if s.Projects[i].Name == name {
			return &s.Projects[i]
		}
	}
	return nil
}

// release 查找某项目的某版本（跨渠道，含已撤销项）。
func (s *Snapshot) release(project, version string) (*Project, *Entry) {
	p := s.project(project)
	if p == nil {
		return nil, nil
	}
	for ci := range p.Channels {
		for i := range p.Channels[ci].Versions {
			if p.Channels[ci].Versions[i].Version == version {
				return p, &p.Channels[ci].Versions[i]
			}
		}
	}
	for i := range p.Withdrawn {
		if p.Withdrawn[i].Version == version {
			return p, &p.Withdrawn[i]
		}
	}
	return p, nil
}
