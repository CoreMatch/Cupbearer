package website

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// handler 持有数据源与挂载点。站点是只读的，因此缓存一份快照即可
// 把每次页面请求的目录扫描次数压到 cache_bound_seconds 一次。
type handler struct {
	provider Provider
	base     string

	mu       sync.Mutex
	cached   *Snapshot
	cachedAt time.Time
}

// view 是页面渲染所需的全部已格式化数据。
type view struct {
	Title     string
	Subtitle  string
	Base      string
	Site      siteView
	Generated string
	Body      template.HTML
	SiteCSS   string

	NeverSynced bool
	Projects    []projectRow
	Freshness   string

	Project  *projectDetail
	Release  *releaseDetail
	Status   *statusView
	Setup    *setupView
	NotFound *notFoundView
}

type siteView struct {
	NodeName string
	RoleText string
	Exposure string
}

type projectRow struct {
	Name        string
	URL         string
	Description string
	Summary     string
	Latest      []string // 与 Channels 顺序一致的"各渠道最新"
	Count       int
}

type projectDetail struct {
	Name          string
	Description   string
	Empty         bool
	ChannelFilter string
	WithdrawnNote string
	Channels      []channelView
}

type channelView struct {
	Name     string
	Latest   string
	Versions []versionRow
	Empty    bool
}

type versionRow struct {
	Version   string
	URL       string
	Seq       string
	Published string
	FileCount string
	Flags     string
}

type releaseDetail struct {
	Project      string
	Channel      string
	Version      string
	Seq          string
	Published    string
	Notes        string
	Yanked       bool
	Deprecated   bool
	RemoveAt     string
	Files        []fileRow
	Empty        bool
	DownloadNote string
}

type fileRow struct {
	Platform string
	Name     string
	Link     string // 空 = 不给下载链接（本节点不持有字节）
	Size     string
	Digest   string
	Source   string
}

type statusView struct {
	TierText        string
	Upstream        string
	LastSync        string
	Interval        string
	LatestPublished string
	Used            string
	Budget          string
	Projects        string
	Versions        string
	Blobs           string
	Freshness       string
	ActiveRuns      string
	Cache           string
	Failures        []failureRow
	NoFailures      bool
}

type failureRow struct {
	Where  string
	Class  string
	Detail string
}

type setupView struct {
	Example     string
	DistURL     string
	SiteURL     string
	RootKeyID   string
	Fingerprint string
	PollBound   string
}

type notFoundView struct {
	Heading string
	Reason  string
}

// 页面只用最小内联样式：公开站要在文本浏览器里也可读，
// 不引入外部资源、脚本与字体。
const pageCSS = `body{font:15px/1.6 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;margin:0;padding:24px;max-width:60rem;color:#1b1f24;background:#fff}
h1{font-size:1.4rem;margin:0 0 4px}h2{font-size:1.1rem;margin:28px 0 8px}nav a{margin-right:14px}
.sub{color:#5b6570;margin:0 0 20px}table{border-collapse:collapse;width:100%;margin:0 0 12px}
th,td{text-align:left;padding:6px 8px;border-bottom:1px solid #e3e7eb;vertical-align:top}
.th{font-weight:600}.num{text-align:right;white-space:nowrap}.tag{border:1px solid #c9d1d9;border-radius:3px;padding:0 4px;font-size:.85em}
.warn{border-left:4px solid #d29922;padding:8px 12px;background:#fff8e6;margin:12px 0}
.err{border-left:4px solid #cf222e;padding:8px 12px;background:#fff5f5;margin:12px 0}
pre{background:#f6f8fa;padding:12px;overflow:auto;border-radius:4px}code{font:inherit}
a{color:#0969da;text-decoration:none}a:hover{text-decoration:underline}
footer{margin-top:32px;color:#5b6570;border-top:1px solid #e3e7eb;padding-top:12px}`

const layout = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · {{.Site.NodeName}}</title>
<style>{{.SiteCSS}}</style></head><body>
<h1><a href="{{.Base}}/">{{.Site.NodeName}}</a></h1>
<p class="sub">{{.Subtitle}}</p>
<nav>
<a href="{{.Base}}/">概览</a>
<a href="{{.Base}}/projects">项目</a>
<a href="{{.Base}}/status">状态</a>
<a href="{{.Base}}/setup/downstream">下游接入</a>
</nav>
{{.Body}}
<footer>本页面由该分发节点直接渲染，只公布已验证的 release 元数据；不含令牌、私钥与宿主路径。
生成于 {{.Generated}}。</footer>
</body></html>`

const homeBody = `{{if .NeverSynced}}<div class="warn">本节点尚未完成首次同步，目录为空（这是"从未同步"，不是"目录不可用"）。</div>{{end}}
<h2 class="th">项目（{{len .Projects}}）</h2>
{{if .Projects}}<table><thead><tr><th>项目</th><th>release</th><th>candidate</th><th>ci</th><th>版本数</th></tr></thead><tbody>
{{range .Projects}}<tr><td><a href="{{.URL}}">{{.Name}}</a>{{if .Description}}<div class="sub">{{.Description}}</div>{{end}}</td>
{{range .Latest}}<td>{{.}}</td>{{end}}<td class="num">{{.Count}}</td></tr>{{end}}
</tbody></table>{{else}}<p>本节点当前没有可公开浏览的 release 目录（空目录，非不可用）。</p>{{end}}
<h2 class="th">目录新鲜度</h2>
<p>{{.Freshness}}</p>`

const projectsBody = `<h2 class="th">全部项目（{{len .Projects}}）</h2>
{{if .Projects}}<table><thead><tr><th>项目</th><th>各渠道最新</th><th>版本数</th></tr></thead><tbody>
{{range .Projects}}<tr><td><a href="{{.URL}}">{{.Name}}</a>{{if .Description}}<div class="sub">{{.Description}}</div>{{end}}</td>
<td>{{.Summary}}</td><td class="num">{{.Count}}</td></tr>{{end}}
</tbody></table>{{else}}<p>本节点当前没有可公开浏览的项目（空目录，非不可用）。</p>{{end}}`

const projectBody = `<h2 class="th">{{.Project.Name}}</h2>
{{if .Project.Description}}<p class="sub">{{.Project.Description}}</p>{{end}}
{{if .Project.ChannelFilter}}<p class="sub">已按渠道 {{.Project.ChannelFilter}} 过滤。</p>{{end}}
{{if .Project.Empty}}<p>该项目在本节点没有可公开的版本（空目录，非不可用）。</p>{{end}}
{{if .Project.WithdrawnNote}}<p class="sub">{{.Project.WithdrawnNote}}</p>{{end}}
{{range .Project.Channels}}<h2 class="th">渠道 {{.Name}}</h2>
<p class="sub">最新：{{.Latest}}</p>
{{if .Empty}}<p>该渠道没有可公开版本。</p>{{else}}
<table><thead><tr><th>版本</th><th>发布序号</th><th>发布时间</th><th>文件数</th><th>状态</th></tr></thead><tbody>
{{range .Versions}}<tr><td><a href="{{.URL}}">{{.Version}}</a></td><td class="num">{{.Seq}}</td>
<td>{{.Published}}</td><td class="num">{{.FileCount}}</td><td>{{.Flags}}</td></tr>{{end}}
</tbody></table>{{end}}{{end}}`

const releaseBody = `<h2 class="th">{{.Release.Project}} / {{.Release.Channel}} / {{.Release.Version}}</h2>
<p class="sub">发布序号 {{.Release.Seq}} · 发布时间 {{.Release.Published}}</p>
{{if .Release.Notes}}<p>{{.Release.Notes}}</p>{{end}}
{{if .Release.Yanked}}<div class="warn">该版本已被撤销（yanked）：链接仍在本页以保持可解释，但不应再被采用。</div>{{end}}
{{if .Release.Deprecated}}<div class="warn">该版本已被标记废弃（deprecated）。</div>{{end}}
{{if .Release.RemoveAt}}<div class="warn">该版本处于宽限期，计划 {{.Release.RemoveAt}} 之后移除。</div>{{end}}
{{if .Release.DownloadNote}}<div class="warn">{{.Release.DownloadNote}}</div>{{end}}
<h2 class="th">文件</h2>
{{if .Release.Empty}}<p>本节点没有该版本可提供的文件。</p>{{else}}
<table><thead><tr><th>平台</th><th>文件名</th><th>大小</th><th>SHA-256</th><th>字节来源</th></tr></thead><tbody>
{{range .Release.Files}}<tr><td>{{.Platform}}</td>
<td>{{if .Link}}<a href="{{.Link}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}</td>
<td class="num">{{.Size}}</td><td>{{.Digest}}</td><td>{{.Source}}</td></tr>{{end}}
</tbody></table>{{end}}
<h2 class="th">完整性</h2>
<p>清单与密钥环经根密钥签名验证后才进入本目录；上表摘要即本节点持有的 sha256 值，
取件后会按同一摘要再次校验。</p>`

const statusBody = `<h2 class="th">节点</h2>
<table><tbody>
<tr><td class="th">角色</td><td>{{.Site.RoleText}}</td></tr>
<tr><td class="th">目录暴露</td><td>{{.Site.Exposure}}</td></tr>
<tr><td class="th">层级</td><td>{{.Status.TierText}}</td></tr>
<tr><td class="th">页面/代理缓存上限</td><td>{{.Status.Cache}}</td></tr>
</tbody></table>
<h2 class="th">同步</h2>
<table><tbody>
<tr><td class="th">上游</td><td>{{.Status.Upstream}}</td></tr>
<tr><td class="th">最近成功同步</td><td>{{.Status.LastSync}}</td></tr>
<tr><td class="th">同步周期</td><td>{{.Status.Interval}}</td></tr>
<tr><td class="th">目录状态</td><td>{{.Status.Freshness}}</td></tr>
{{if .Status.LatestPublished}}<tr><td class="th">最新发布时间</td><td>{{.Status.LatestPublished}}</td></tr>{{end}}
<tr><td class="th">在飞运行</td><td>{{.Status.ActiveRuns}}</td></tr>
</tbody></table>
<h2 class="th">存储</h2>
<table><tbody>
<tr><td class="th">项目 / 版本 / 字节对象</td><td>{{.Status.Projects}} / {{.Status.Versions}} / {{.Status.Blobs}}</td></tr>
<tr><td class="th">已用 / 预算</td><td>{{.Status.Used}} / {{.Status.Budget}}</td></tr>
</tbody></table>
<h2 class="th">未决失败</h2>
{{if .Status.NoFailures}}<p>没有未决失败。</p>{{else}}
<table><thead><tr><th>目标</th><th>归类</th><th>说明</th></tr></thead><tbody>
{{range .Status.Failures}}<tr><td>{{.Where}}</td><td>{{.Class}}</td><td>{{.Detail}}</td></tr>{{end}}
</tbody></table>{{end}}`

const setupBody = `<p>本节点接受下游登记。登记由该节点的运维在管理面完成
（<code>cupbearer distribution admin node add --name &lt;下游名&gt;</code>，即
<code>POST /v1/admin/nodes</code>）：节点私钥只在那一次响应里出现一次，请当场写入
下游的凭据文件。</p>
<h2 class="th">1. 两份输入文件</h2>
<p>下游需要一份配置文件（下面可直接复制）与一份凭据文件（0600，含
<code>node_id</code>、<code>node_private_key</code>，以及通过可信渠道取得的上级
<code>root_public_key</code>，root key <code>{{.Setup.RootKeyID}}</code>{{if .Setup.Fingerprint}}，指纹
{{.Setup.Fingerprint}}{{end}}）。密钥值不出现在本页面。</p>
<h2 class="th">2. 配置示例</h2>
<pre>{{.Setup.Example}}</pre>
<p>示例里的 <code>mirror.upstream_base_url</code> 用的是本次请求看到的分发监听地址
<code>{{.Setup.DistURL}}</code>。站点地址与分发地址可以不同：若部署者用另一个对外域名
提供取件与同步，请把该值改成那个地址（当前页面地址是 <code>{{.Setup.SiteURL}}</code>）。</p>
<h2 class="th">3. 启动与确认</h2>
<p>启动下游节点：<code>cupbearer distribution server</code>（按本地约定给出配置与凭据文件路径）。</p>
<p>确认首次同步成功：打开 <a href="{{.Base}}/status">状态页</a>查看"最近成功同步"与目录状态；
运维面 <code>GET /api/v1/distribution/sync/runs</code> 的最新记录给出该轮运行的结果与失败归类。
随后从<a href="{{.Base}}/projects">项目目录</a>里按平台取一次文件，核对页面上的 SHA-256 与本地
计算结果一致，即确认交付面可用。</p>
{{if .Setup.PollBound}}<p>{{.Setup.PollBound}}</p>{{end}}`

const notFoundBody = `<h2 class="th">{{.NotFound.Heading}}</h2>
<p>{{.NotFound.Reason}}</p>
<p><a href="{{.Base}}/">返回目录首页</a></p>`

var tmpl = template.Must(template.New("layout").Parse(layout))

func body(name, text string) *template.Template {
	return template.Must(template.New(name).Parse(text))
}

var bodies = map[string]*template.Template{
	"home":     body("home", homeBody),
	"projects": body("projects", projectsBody),
	"project":  body("project", projectBody),
	"release":  body("release", releaseBody),
	"status":   body("status", statusBody),
	"setup":    body("setup", setupBody),
	"notfound": body("notfound", notFoundBody),
}

// render 输出整页 HTML（含缓存上限头）。
func (h *handler) render(c *gin.Context, name string, v *view, status int) {
	var out strings.Builder
	if err := bodies[name].Execute(&out, v); err != nil {
		c.String(http.StatusInternalServerError, "catalogue page could not be rendered: %v", err)
		return
	}
	v.Body = template.HTML(out.String()) // 内容由本节点已验证元数据经 html/template 转义生成
	v.SiteCSS = pageCSS
	var page strings.Builder
	if err := tmpl.Execute(&page, v); err != nil {
		c.String(http.StatusInternalServerError, "catalogue page could not be rendered: %v", err)
		return
	}
	c.Header("Cache-Control", fmt.Sprintf("public, max-age=%d", h.cacheBound()))
	c.Data(status, "text/html; charset=utf-8", []byte(page.String()))
}

// cacheBound 返回本节点的缓存上界（秒），缺省 60。
func (h *handler) cacheBound() int {
	if cb := h.provider.SiteSummary().CacheBound; cb > 0 {
		return cb
	}
	return defaultCacheBoundSeconds
}

const defaultCacheBoundSeconds = 60

// snapshotCached 返回页面所需快照：缓存上界之内复用上一次结果，因此刷新
// 失败的突发不会把目录扫描变成每请求一次。一次失败的刷新要让最后可用的
// 条目继续可读并显式显示其年龄（规格 §3），所以只有从未成功读到目录时
// 才把错误交给调用方（→ 503 catalog_index_unavailable）。
func (h *handler) snapshotCached() (*Snapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ttl := time.Duration(maxInt(h.cacheBound(), 1)) * time.Second
	if h.cached != nil && time.Since(h.cachedAt) < ttl {
		return h.cached, nil
	}
	s, err := h.provider.CatalogSnapshot()
	if err != nil {
		if h.cached == nil {
			return nil, err
		}
		cp := *h.cached
		cp.Status.Freshness = "stale"
		cp.Status.FreshnessDetail = "目录刷新失败（" + err.Error() +
			"），以下为最后一次可用快照"
		return &cp, nil
	}
	h.cached = s
	h.cachedAt = time.Now()
	return s, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func agoText(at string) string {
	if at == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}
