// 公开镜像目录站的数据供给（规格 §3）：把本节点已验证的目录、同步事实
// 与下游接入信息整成 website 包需要的快照。
//
// 三态在这里就分开：目录读不出来（错误 → 503）、目录为空（有项目但无
// 可公开版本 → 空列表）、某个版本不存在或已被撤销（404，撤销版本仍可
// 直达详情页）。暴露模式（full/upstream/limited）只影响"列不列出来"，
// 从不改动产物可读性——站点开关与匿名读取规则彼此独立。
package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/website"
)

// requestBase 返回本次请求看到的监听器来源。
// 本节点不掌握部署者的对外域名（它由前置代理决定），因此按请求宿主公布。
func requestBase(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	scheme := "http"
	if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	if c.Request.Host == "" {
		return ""
	}
	return scheme + "://" + c.Request.Host
}

// SiteSummary 是便宜的配置视图：站点开关、暴露模式、节点名与缓存上界。
func (s *Server) SiteSummary() website.Site {
	return website.Site{
		Enabled:  s.cfg.WebsiteExposed(),
		Exposure: s.cfg.WebsiteExposure(),
		// 匿名取件是否可行由 node.public 决定：私有节点开了站点也不能
		// 因为开站而给出可执行下载链接（规格 §3）。
		AnonymousReads: s.cfg.Node.Public,
		NodeName:       s.nodeName(),
		Role:           s.roleText(),
		CacheBound:     s.cfg.EffectiveCacheBoundSeconds(),
	}
}

// nodeName 返回节点自报名（配置未填时用数据目录里的元信息）。
func (s *Server) nodeName() string {
	if d := s.cfg.Node.Description; strings.TrimSpace(d) != "" {
		return strings.TrimSpace(d)
	}
	if meta, err := s.store.NodeMeta(); err == nil && meta.Name != "" {
		return meta.Name
	}
	if s.cfg.Node.Role == "root" {
		return "分发原站"
	}
	return "分发镜像"
}

func (s *Server) roleText() string {
	if s.cfg.Node.Role == "root" {
		return "origin"
	}
	return "mirror"
}

// CatalogSnapshot 汇总本站可公开浏览的目录与节点事实。
func (s *Server) CatalogSnapshot() (*website.Snapshot, error) {
	records, err := s.store.AllVersions()
	if err != nil {
		return nil, err
	}
	used, blobs, err := s.store.Usage()
	if err != nil {
		return nil, err
	}

	// 按项目→渠道分桶；已撤销版本另存一份供详情页直达。
	byProject := map[string]*projectBucket{}
	byRef := func(project, channel string) *channelBucket {
		pb := byProject[project]
		if pb == nil {
			pb = &projectBucket{channels: map[string]*channelBucket{}}
			byProject[project] = pb
		}
		cb := pb.channels[channel]
		if cb == nil {
			cb = &channelBucket{}
			pb.channels[channel] = cb
		}
		return cb
	}

	versions := 0
	var latestPublished time.Time
	for _, rec := range records {
		m := rec.Manifest
		if m == nil || !s.websiteAllows(m.Project, m.Channel) {
			continue
		}
		versions++
		if at := parseTime(m.PublishedAt); at.After(latestPublished) {
			latestPublished = at
		}
		entry := website.Entry{
			Project:     m.Project,
			Channel:     m.Channel,
			Version:     m.Version,
			Seq:         m.Seq,
			PublishedAt: m.PublishedAt,
			RemoveAt:    rec.State.RemoveAt,
			Yanked:      rec.State.Yanked,
		}
		for _, r := range m.Resources {
			local := s.store.HasBlob(r.Digest)
			entry.Files = append(entry.Files, website.File{
				Platform: r.Platform,
				Name:     r.Name,
				Digest:   r.Digest,
				Size:     r.Size,
				URL:      r.URL,
				Local:    local,
				External: rec.Externals[r.Digest],
			})
		}
		cb := byRef(m.Project, m.Channel)
		if rec.State.Yanked {
			// 已撤销：不进入列表与 latest，但既有链接仍有可解释的详情页。
			cb.withdrawn = append(cb.withdrawn, entry)
			continue
		}
		cb.listed = append(cb.listed, entry)
		byProject[m.Project].count++
	}

	projects := make([]website.Project, 0, len(byProject))
	for name, pb := range byProject {
		p := website.Project{Name: name, Description: s.projectNote(name), Count: pb.count}
		for _, ch := range orderedChannels(pb.channels) {
			cb := pb.channels[ch]
			listed := sortEntries(cb.listed)
			if len(listed) > website.MaxVersionsPerPage {
				listed = listed[:website.MaxVersionsPerPage]
			}
			c := website.Channel{Name: ch, Versions: listed}
			if len(cb.listed) > 0 {
				c.Latest = newest(cb.listed).Version
			}
			p.Channels = append(p.Channels, c)
			p.Withdrawn = append(p.Withdrawn, sortEntries(cb.withdrawn)...)
		}
		projects = append(projects, p)
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })

	snap := &website.Snapshot{
		Site:        s.SiteSummary(),
		Projects:    projects,
		Status:      s.catalogStatus(projects, versions, blobs, used, timeText(latestPublished)),
		Setup:       s.catalogSetup(),
		GeneratedAt: time.Now().UTC(),
	}
	return snap, nil
}

// websiteAllows 按暴露模式判定某项目的某渠道是否列进站点。
// 它只决定"列不列出来"，不改变取件与鉴权规则。
func (s *Server) websiteAllows(project, channel string) bool {
	switch s.cfg.WebsiteExposure() {
	case "limited":
		for _, p := range s.cfg.Website.Projects {
			if p == project {
				return true
			}
		}
		return false
	case "upstream":
		// 跟随父级暴露面：本节点即按渠道订阅策略取得内容，
		// 因此只公布策略允许同步的渠道/项目。
		if s.cfg.Node.Role == "root" {
			return true
		}
		pol, ok := s.cfg.Mirror.Channels[channel]
		if !ok {
			pol = s.cfg.Mirror.Channels["*"]
		}
		switch pol.Policy {
		case "", "none":
			if channel == "release" && !ok {
				return true // 缺省策略：release 全量
			}
			return false
		case "full":
			return true
		case "subscribe":
			for _, p := range pol.Projects {
				if p == project {
					return true
				}
			}
			return false
		default:
			return false
		}
	default: // full
		return true
	}
}

// catalogStatus 汇总状态页要用的节点事实（含目录三态之一）。
func (s *Server) catalogStatus(projects []website.Project, versions, blobs int, used int64, latestPublished string) website.Status {
	st := website.Status{
		Freshness:       "current",
		LatestPublished: latestPublished,
		UpstreamBaseURL: s.cfg.Mirror.UpstreamBaseURL,
		UpstreamKnown:   s.cfg.MirrorConfigured(),
		SyncIntervalSec: s.cfg.EffectiveSyncInterval(),
		Projects:        len(projects),
		Versions:        versions,
		Blobs:           blobs,
		BytesUsed:       used,
		DiskBudgetBytes: s.cfg.Mirror.Storage.DiskBudgetBytes,
		NodeTier:        s.Tier(),
		CacheBoundSec:   s.cfg.EffectiveCacheBoundSeconds(),
	}
	s.runMu.Lock()
	if s.activeRun != nil {
		st.ActiveRuns = 1
	}
	lastSuccess := s.lastSuccess
	s.runMu.Unlock()

	// 运行历史按开始时间升序返回，最后一条即最近一轮。
	runs, err := s.store.ListSyncRuns()
	if err == nil && len(runs) > 0 {
		latest := runs[len(runs)-1]
		st.LastSyncState = latest.State
		st.LastSyncOutcome = latest.OutcomeClass
		if latest.State == model.SyncRunStateRunning {
			st.ActiveRuns = 1
		}
		for _, f := range latest.Failures {
			if len(st.RecentFailures) >= 10 {
				break
			}
			st.RecentFailures = append(st.RecentFailures, website.Failure{
				Project: f.Project, Channel: f.Channel, Version: f.Version,
				Detail: f.Detail, Class: f.OutcomeClass,
			})
		}
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].State != model.SyncRunStateSucceeded {
				continue
			}
			if at := runs[i].FinishedAt; at != "" {
				lastSuccess = maxTime(lastSuccess, parseTime(at))
			}
			break
		}
	}
	if !lastSuccess.IsZero() {
		st.LastSyncAt = lastSuccess.UTC().Format(time.RFC3339)
	}
	if s.cfg.Node.Role == "root" {
		// 原站没有"上游新鲜度"可言：目录就是本地发布记录，报告发布新鲜度。
		if latestPublished == "" {
			st.Freshness = "never"
			st.FreshnessDetail = "本节点尚未发布任何版本"
			return st
		}
		st.Freshness = "current"
		st.FreshnessDetail = "最新发布时间 " + latestPublished
		return st
	}
	switch {
	case lastSuccess.IsZero():
		st.Freshness = "never"
		st.FreshnessDetail = "尚未完成首次同步"
	case len(st.RecentFailures) > 0 || st.LastSyncState == model.SyncRunStatePartial:
		st.Freshness = "partial"
		if st.FreshnessDetail == "" {
			st.FreshnessDetail = "最近一轮同步存在未决条目"
		}
	case st.LastSyncState != "" && st.LastSyncState != model.SyncRunStateSucceeded:
		st.Freshness = "stale"
		if st.FreshnessDetail == "" {
			st.FreshnessDetail = "最近一轮同步未成功（" + orEmpty(st.LastSyncState, "?") + "）"
		}
	}
	return st
}

// parseTime 解析 RFC3339 时间；不可解析返回零值。
func parseTime(at string) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(at))
	if err != nil {
		return time.Time{}
	}
	return t
}

// timeText 把零值时间渲染成空串（页面上据此省略该行）。
func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func orEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// catalogSetup 给出下游接入页要公布的公开事实（不含任何密钥值）。
func (s *Server) catalogSetup() website.Setup {
	out := website.Setup{
		AcceptsRegistrations: s.registrationSupported(),
		Channels:             []string{"release"},
		MinPollIntervalSec:   s.cfg.Node.Limits.SyncMinIntervalSeconds,
	}
	if kr := s.keyringPayload(); kr != nil && kr.Root.KeyID != "" {
		out.RootKeyID = kr.Root.KeyID
		out.RootKeyFingerprint = keyFingerprint(kr.Root.PublicKey)
	}
	return out
}

// keyFingerprint 把 base64 公钥压成便于口头核对的十六进制指纹。
func keyFingerprint(encoded string) string {
	raw, err := decodeKeyBytes(encoded)
	if err != nil {
		// 解不出来就不公布指纹（页面宁可少一行，也不把密钥原文印上去）。
		return ""
	}
	sum := sha256.Sum256(raw)
	return strings.ToUpper(hex.EncodeToString(sum[:16]))
}

func decodeKeyBytes(encoded string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
}

// projectNote 给出项目页的一句可核对说明：本节点用什么密钥接受它的内容。
// 没有密钥环（尚未同步/尚未初始化）时返回空串，页面上就不出现这一行。
func (s *Server) projectNote(name string) string {
	if kr := s.keyringPayload(); kr != nil {
		if entry, ok := kr.Projects[name]; ok && entry.KeyID != "" {
			return "该项目由密钥 " + entry.KeyID + " 签署，本节点只接受验签通过的版本。"
		}
	}
	return ""
}

// channelBucket 是某项目某渠道下拆好的两份列表（公开浏览 / 仅详情页可达）。
type channelBucket struct {
	listed    []website.Entry
	withdrawn []website.Entry
}

// projectBucket 是一个项目的分渠道桶与可公开版本计数。
type projectBucket struct {
	channels map[string]*channelBucket
	count    int
}

// orderedChannels 返回展示顺序：release、candidate、ci，其余按名字排在后面。
func orderedChannels(channels map[string]*channelBucket) []string {
	out := make([]string, 0, len(channels))
	for _, preferred := range []string{"release", "candidate", "ci"} {
		if _, ok := channels[preferred]; ok {
			out = append(out, preferred)
		}
	}
	var rest []string
	for name := range channels {
		if name != "release" && name != "candidate" && name != "ci" {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func sortEntries(entries []website.Entry) []website.Entry {
	out := append([]website.Entry(nil), entries...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq > out[j].Seq
		}
		return out[i].PublishedAt > out[j].PublishedAt
	})
	return out
}

func newest(entries []website.Entry) website.Entry {
	best := entries[0]
	for _, e := range entries[1:] {
		if e.Seq > best.Seq {
			best = e
		}
	}
	return best
}

// mountWebsite 把公开目录站挂到分发监听器的站点 base path 下（开关独立：
// 它不改变任何取件与鉴权规则）。
func mountWebsite(r gin.IRouter, s *Server) {
	website.Mount(r, s, s.cfg.EffectiveWebsiteBasePath())
}
