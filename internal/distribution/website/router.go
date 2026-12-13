// 公开目录站的路由（MC-Contract docs/api/openapi/ha-cupbearer.yaml 以
// root-relative 路径登记这六个文档端点，站点挂在分发监听器配置的
// website.base_path 下，缺省 /_mirror）。
//
// 本文件是路由登记处：路径必须写成字面量，供防漂移校验脚本提取；
// 组前缀走变量，因此这些路径在契约里就是 /、/projects、/projects/{project}、
// /releases/{project}/{version}、/status、/setup/downstream。
package website

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Mount 把站点挂到给定路由器的站点 base path 下。
func Mount(r gin.IRouter, p Provider, basePath string) {
	h := &handler{provider: p, base: strings.TrimRight(basePath, "/")}
	g := r.Group(h.base)
	g.GET("/", h.home)
	g.GET("/projects", h.projects)
	g.GET("/projects/:project", h.project)
	g.GET("/releases/:project/:version", h.release)
	g.GET("/status", h.status)
	g.GET("/setup/downstream", h.setup)
}

// notExposed 处理"本站点未开启"：独立开关关掉时整站 404，
// 不给任何线索说明这里曾经有过页面。返回 false 表示已应答。
func (h *handler) notExposed(c *gin.Context) bool {
	if h.provider.SiteSummary().Enabled {
		return false
	}
	c.Header("X-Error-Code", "catalog_website_not_exposed")
	h.render(c, "notfound", &view{
		Title:    "未找到",
		Site:     h.siteView(),
		Base:     h.base,
		NotFound: &notFoundView{Heading: "404 · 本节点没有公开目录站点", Reason: "该节点的目录站点未开启。"},
	}, http.StatusNotFound)
	return true
}

// unavailable 处理"目录不可用"（与"空目录"和"没有这个版本"三态区分）。
func (h *handler) unavailable(c *gin.Context, err error) {
	c.Header("X-Error-Code", "catalog_index_unavailable")
	h.render(c, "notfound", &view{
		Title: "目录不可用",
		Site:  h.siteView(),
		Base:  h.base,
		NotFound: &notFoundView{Heading: "503 · 目录索引当前不可用",
			Reason: "本节点暂时读不出目录索引：" + err.Error()},
	}, http.StatusServiceUnavailable)
}

func (h *handler) siteView() siteView {
	s := h.provider.SiteSummary()
	return siteView{NodeName: s.NodeName, RoleText: roleText(s.Role), Exposure: s.Exposure}
}

func roleText(role string) string {
	if role == "mirror" {
		return "下游镜像"
	}
	return "原站"
}

// snapshot 取快照（带缓存上界）并处理"目录完全不可用"状态。
func (h *handler) snapshot(c *gin.Context) *Snapshot {
	s, err := h.snapshotCached()
	if err != nil {
		h.unavailable(c, err)
		return nil
	}
	return s
}

// displayChannels 是索引页固定展示的渠道顺序（与表头一致，保证列对齐）。
var displayChannels = []string{"release", "candidate", "ci"}

func (h *handler) newView(title, subtitle string, s *Snapshot) *view {
	return &view{
		Title:     title,
		Subtitle:  subtitle,
		Base:      h.base,
		Site:      h.siteView(),
		Generated: time.Now().UTC().Format(time.RFC3339),
		Freshness: freshnessLine(s),
	}
}

func (h *handler) home(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	v := h.newView("公开目录", "本节点对外提供的分发目录", s)
	v.Projects = h.projectRows(s)
	v.NeverSynced = s.Status.Freshness == "never"
	h.render(c, "home", v, http.StatusOK)
}

func (h *handler) projects(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	v := h.newView("项目", "本节点公布的全部项目", s)
	v.Projects = h.projectRows(s)
	h.render(c, "projects", v, http.StatusOK)
}

func (h *handler) project(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	name := strings.TrimSpace(c.Param("project"))
	wantChannel := strings.TrimSpace(c.Query("channel"))
	p := s.project(name)
	if p == nil {
		h.missing(c, "catalog_project_not_found", "404 · 没有这个公开项目",
			"本节点没有公布名为 "+name+" 的项目，或它被本站的暴露模式隐藏（未列出，而非不可用）。")
		return
	}
	detail := &projectDetail{
		Name:          p.Name,
		Description:   p.Description,
		Empty:         p.Count == 0,
		ChannelFilter: orText(wantChannel, ""),
	}
	if n := len(p.Withdrawn); n > 0 {
		detail.WithdrawnNote = "另有 " + strconv.Itoa(n) +
			" 个已撤销版本不在下方列表里（公开目录不列出已撤回项），但其版本详情页仍然可达。"
	}
	for _, ch := range p.Channels {
		if wantChannel != "" && ch.Name != wantChannel {
			continue
		}
		cv := channelView{Name: ch.Name, Latest: ch.Latest, Empty: len(ch.Versions) == 0}
		if cv.Latest == "" {
			cv.Latest = "—"
		}
		for _, e := range ch.Versions {
			cv.Versions = append(cv.Versions, h.versionRow(&e))
		}
		detail.Channels = append(detail.Channels, cv)
	}
	v := h.newView(p.Name, "项目版本列表", s)
	v.Project = detail
	h.render(c, "project", v, http.StatusOK)
}

func (h *handler) release(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	project := strings.TrimSpace(c.Param("project"))
	version := strings.TrimSpace(c.Param("version"))
	if s.project(project) == nil {
		h.missing(c, "catalog_project_not_found", "404 · 没有这个公开项目",
			"本节点没有公布名为 "+project+" 的项目，或它被本站的暴露模式隐藏。")
		return
	}
	_, entry := s.release(project, version)
	if entry == nil {
		h.missing(c, "catalog_release_not_found", "404 · 没有这个版本",
			"本项目在本节点没有 "+version+" 这个可公开版本（已下架的版本不会出现在目录里）。")
		return
	}
	d := &releaseDetail{
		Project:    entry.Project,
		Channel:    entry.Channel,
		Version:    entry.Version,
		Seq:        strconv.FormatInt(entry.Seq, 10),
		Published:  text(entry.PublishedAt),
		Notes:      entry.Notes,
		Yanked:     entry.Yanked,
		Deprecated: entry.Deprecated,
		RemoveAt:   entry.RemoveAt,
	}
	for _, f := range entry.Files {
		row := fileRow{
			Platform: f.Platform,
			Name:     f.Name,
			Size:     humanBytes(f.Size),
			Digest:   shortDigest(f.Digest),
			Source:   "本节点",
		}
		if f.Local {
			if s.Site.AnonymousReads {
				row.Link = h.link(f)
			} else {
				// 私有节点不因开了站点就对匿名访客给出字节：不渲染成链接，
				// 否则"每个下载动作都指向它宣称的文件"就会落空。
				row.Source = "本节点（取件需凭据）"
			}
		} else {
			row.Source = "上游/外部兜底"
		}
		d.Files = append(d.Files, row)
	}
	if !s.Site.AnonymousReads {
		d.DownloadNote = "本节点未开放匿名取件（node.public 关闭）：公开目录只公布规范 URL 与本节点持有的摘要，" +
			"取回字节需要下游凭据。"
	}
	d.Empty = len(d.Files) == 0
	v := h.newView(project+" "+version, "版本详情", s)
	v.Release = d
	h.render(c, "release", v, http.StatusOK)
}

func (h *handler) status(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	st := s.Status
	sv := &statusView{
		TierText:   tierText(st.NodeTier),
		Upstream:   upstreamText(st),
		LastSync:   lastSyncText(st),
		Interval:   intervalText(st.SyncIntervalSec),
		// 模板里这一行是可选渲染，字段漏填会让整个状态页 500。
		LatestPublished: text(st.LatestPublished),
		Used:       humanBytes(st.BytesUsed),
		Budget:     budgetText(st.DiskBudgetBytes),
		Projects:   strconv.Itoa(st.Projects),
		Versions:   strconv.Itoa(st.Versions),
		Blobs:      strconv.Itoa(st.Blobs),
		Freshness:  freshnessText(st),
		ActiveRuns: strconv.Itoa(st.ActiveRuns),
		Cache:      strconv.Itoa(maxInt(st.CacheBoundSec, h.cacheBound())) + " 秒",
		NoFailures: len(st.RecentFailures) == 0,
	}
	for _, f := range st.RecentFailures {
		sv.Failures = append(sv.Failures, failureRow{
			Where: strings.Join([]string{f.Project, f.Channel, f.Version}, " / "),
			Class: f.Class, Detail: f.Detail,
		})
	}
	v := h.newView("状态", "节点与同步状态", s)
	v.Status = sv
	h.render(c, "status", v, http.StatusOK)
}

func (h *handler) setup(c *gin.Context) {
	if h.notExposed(c) {
		return
	}
	s := h.snapshot(c)
	if s == nil {
		return
	}
	su := s.Setup
	if !su.AcceptsRegistrations {
		// 契约：本节点不支持下游登记时，这页是 404，而不是给一份无法完成的指引。
		h.missing(c, "mirror_registration_unsupported", "404 · 本节点不接受下游登记",
			"该节点的配置或角色不开放下游登记（管理面 POST /v1/admin/nodes 在此不可用）。")
		return
	}
	channels := su.Channels
	if len(channels) == 0 {
		channels = []string{"release"}
	}
	var b strings.Builder
	dist := orText(su.DistributionBaseURL, h.origin(c))
	if dist == "" {
		dist = "https://<本节点对外分发地址>"
	}
	b.WriteString("node:\n  role: mirror\n  listen: 127.0.0.1:2780\n  data_dir: ./mirror-data\n")
	b.WriteString("mirror:\n  upstream_base_url: " + dist + "\n")
	b.WriteString("  sync_interval_seconds: 3600\n  channels:\n")
	for _, ch := range channels {
		b.WriteString("    " + ch + ":\n      policy: subscribe\n      projects: [项目名]\n")
	}
	b.WriteString("\nwebsite:\n  enabled: false\n")
	b.WriteString("\n# 凭据文件（0600）：node_id 与只出现一次的 node_private_key，")
	b.WriteString("\n# 以及通过可信渠道取得的上级 root_public_key。")
	sv := &setupView{
		Example:     b.String(),
		DistURL:     dist,
		SiteURL:     h.origin(c),
		RootKeyID:   text(su.RootKeyID),
		Fingerprint: su.RootKeyFingerprint,
	}
	if su.MinPollIntervalSec > 0 {
		sv.PollBound = "本上级对子节点的最小轮询间隔为 " + strconv.Itoa(su.MinPollIntervalSec) +
			" 秒，更密的轮询会返回 429。"
	}
	v := h.newView("下游接入", "把另一个 Cupbearer 接为本节点的下游", s)
	v.Setup = sv
	h.render(c, "setup", v, http.StatusOK)
}

func (h *handler) missing(c *gin.Context, code, heading, reason string) {
	c.Header("X-Error-Code", code)
	h.render(c, "notfound", &view{
		Title:    "未找到",
		Site:     h.siteView(),
		Base:     h.base,
		NotFound: &notFoundView{Heading: heading, Reason: reason},
	}, http.StatusNotFound)
}

// projectRows 把目录压成索引行（每渠道最新 + 总数）。
// Latest 严格按 displayChannels 顺序补齐（缺渠道用占位符），其余渠道追加在后，
// 这样概览页的固定表头不会因某项目缺少某渠道而错位。
func (h *handler) projectRows(s *Snapshot) []projectRow {
	out := make([]projectRow, 0, len(s.Projects))
	for _, p := range s.Projects {
		row := projectRow{
			Name:        p.Name,
			URL:         h.base + "/projects/" + p.Name,
			Description: p.Description,
			Count:       p.Count,
		}
		latest := func(name string) (string, bool) {
			for _, ch := range p.Channels {
				if ch.Name == name {
					if ch.Latest == "" {
						return "—", true
					}
					return ch.Latest, true
				}
			}
			return "", false
		}
		sum := make([]string, 0, len(p.Channels))
		for _, name := range displayChannels {
			v, ok := latest(name)
			if !ok {
				v = "—"
			} else {
				sum = append(sum, name+" "+v)
			}
			row.Latest = append(row.Latest, v)
		}
		// 其余渠道（若有）只进"各渠道最新"摘要，不占概览页的固定列。
		for _, ch := range p.Channels {
			if ch.Name == "release" || ch.Name == "candidate" || ch.Name == "ci" {
				continue
			}
			v := orText(ch.Latest, "—")
			sum = append(sum, ch.Name+" "+v)
		}
		row.Summary = strings.Join(sum, " · ")
		out = append(out, row)
	}
	return out
}

func (h *handler) versionRow(e *Entry) versionRow {
	flags := make([]string, 0, 3)
	if e.Yanked {
		flags = append(flags, "已撤销")
	}
	if e.Deprecated {
		flags = append(flags, "已废弃")
	}
	if e.RemoveAt != "" {
		flags = append(flags, "宽限期至 "+e.RemoveAt)
	}
	local := 0
	for _, f := range e.Files {
		if f.Local {
			local++
		}
	}
	if len(e.Files) > 0 && local < len(e.Files) {
		flags = append(flags, "部分文件需回源")
	}
	return versionRow{
		Version:   e.Version,
		URL:       h.base + "/releases/" + e.Project + "/" + e.Version,
		Seq:       strconv.FormatInt(e.Seq, 10),
		Published: text(e.PublishedAt),
		FileCount: strconv.Itoa(len(e.Files)),
		Flags:     strings.Join(flags, "；"),
	}
}

// link 生成取件链接：清单里的规范路径就是本监听器上的路径
// （站点挂在同一监听器的 base path 下），因此保留既有客户端语义。
func (h *handler) link(f File) string {
	if f.URL != "" {
		return f.URL
	}
	if f.External != "" {
		return f.External
	}
	return ""
}

// origin 返回本次请求看到的站点来源（部署者的对外域名由前置代理决定）。
func (h *handler) origin(c *gin.Context) string {
	scheme := "http"
	if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	if host := c.Request.Host; host != "" {
		return scheme + "://" + host
	}
	return ""
}

func text(s string) string {
	if strings.TrimSpace(s) == "" {
		return "未配置"
	}
	return s
}

func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 16 {
		return d[:16] + "…"
	}
	return d
}

func tierText(tier int) string {
	if tier < 0 {
		return "未知（尚未同步）"
	}
	return "距原站 " + strconv.Itoa(tier) + " 跳"
}

func upstreamText(st Status) string {
	if !st.UpstreamKnown || st.UpstreamBaseURL == "" {
		return "无（本节点即原站）"
	}
	return st.UpstreamBaseURL
}

func lastSyncText(st Status) string {
	if st.LastSyncAt == "" {
		if st.Freshness == "never" {
			return "从未同步"
		}
		return "—"
	}
	out := st.LastSyncAt + "（" + agoText(st.LastSyncAt) + "）"
	if st.LastSyncOutcome != "" {
		out += " · " + st.LastSyncOutcome
	}
	return out
}

func intervalText(sec int) string {
	if sec <= 0 {
		return "未启用定时同步"
	}
	return "每 " + strconv.Itoa(sec) + " 秒"
}

func budgetText(b int64) string {
	if b <= 0 {
		return "未设预算"
	}
	return humanBytes(b)
}

func freshnessText(st Status) string {
	switch st.Freshness {
	case "never":
		return "never — 尚未完成首次同步"
	case "current":
		return "current — 目录与上游一致"
	case "stale":
		return "stale — 目录可用但已过期：" + orText(st.FreshnessDetail, "最近一次同步未成功")
	case "partial":
		return "partial — 部分条目不可用：" + orText(st.FreshnessDetail, "存在未决失败")
	case "unavailable":
		return "unavailable — 目录索引当前不可用：" + st.FreshnessDetail
	default:
		return orText(st.Freshness, "—")
	}
}

func freshnessLine(s *Snapshot) string {
	st := s.Status
	line := freshnessText(st)
	if st.LastSyncAt != "" {
		line += "（最近成功同步 " + agoText(st.LastSyncAt) + "）"
	}
	if s.Site.Role == "origin" {
		line = "原站发布新鲜度：" + orText(st.LastSyncAt, "尚无发布记录")
	}
	return line
}

func orText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
