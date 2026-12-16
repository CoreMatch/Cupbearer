// Package manifest 定义各项目向编排器提交的部署声明（deploy-manifest.yaml）
// 的模型、装载与校验。
//
// 声明分两层：
//   - facts：运行时无关的事实（端口、健康端点、依赖、分组、数据目录等），
//     后续的容器编排复用同一层；
//   - baremetal / container：运行时相关的执行方式。container 段当前冻结
//     （enabled 恒为 false），仅为 schema 预留。
//
// 每个项目在自己仓库根目录放一份 deploy-manifest.yaml；无仓库归属的
// 外部依赖（如 mysql/redis）声明放在 Cupbearer 仓的外部清单目录。
package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/goccy/go-yaml"
)

// FileName 是各项目仓库根目录下的清单文件名。
const FileName = "deploy-manifest.yaml"

// SchemaVersion 是当前清单 schema 版本。
const SchemaVersion = 1

// Manifest 是一个项目的完整部署声明。
type Manifest struct {
	ManifestVersion int    `yaml:"manifest_version" json:"manifest_version"`
	Kind            string `yaml:"kind" json:"kind"` // service | external | plugin
	Project         string `yaml:"project" json:"project"`
	DisplayName     string `yaml:"display_name" json:"display_name"`
	Group           string `yaml:"group" json:"group"`
	ServiceVersion  string `yaml:"service_version" json:"service_version"`
	// Runtime 选择本项目生效的执行形态：baremetal（默认）| container。
	// baremetal 与 container 两段在清单里共存（各自声明该形态怎么跑），
	// 执行时按本选择器互斥取一；部署上下文可用 overrides.<p>.runtime 覆盖
	// （如生产裸金属、隔离环境容器）。
	Runtime   string    `yaml:"runtime" json:"runtime"`
	Facts     Facts     `yaml:"facts" json:"facts"`
	Baremetal Baremetal `yaml:"baremetal" json:"baremetal"`
	Container Container `yaml:"container" json:"container"`
	// Plugin 仅 kind=plugin 清单使用：插件型产物（装进别人进程的 jar 一类）
	// 与它的安装目标。编排器当前只登记与校验这类条目，不执行安装。
	Plugin *PluginSpec `yaml:"plugin,omitempty" json:"plugin,omitempty"`
	// Discovery 可写在部署根目录的清单中，声明子服务清单的递归发现深度；
	// depth=1 表示只发现直接子目录，默认 1，最大 8。
	Discovery DiscoverySpec `yaml:"discovery,omitempty" json:"discovery,omitempty"`
	// Hooks 声明产物文件实际更新后、切换 current 前的部署动作。
	Hooks Hooks `yaml:"hooks,omitempty" json:"hooks,omitempty"`

	// SourcePath 记录装载来源（校验报告用），不参与序列化。
	SourcePath string `yaml:"-" json:"source_path"`
}

type DiscoverySpec struct {
	Depth int `yaml:"depth" json:"depth"`
}

type Hooks struct {
	AfterFileUpdate []FileUpdateAction `yaml:"after_file_update,omitempty" json:"after_file_update,omitempty"`
}

// FileUpdateAction 在裸金属产物通过校验并原子替换后执行。
// Shell 脚本路径相对清单所在目录；密钥只通过 env 或 HTTP 头/体引用。
type FileUpdateAction struct {
	Name           string            `yaml:"name,omitempty" json:"name,omitempty"`
	Type           string            `yaml:"type" json:"type"` // shell | http
	Script         string            `yaml:"script,omitempty" json:"script,omitempty"`
	Args           []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env            map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	URL            string            `yaml:"url,omitempty" json:"url,omitempty"`
	Method         string            `yaml:"method,omitempty" json:"method,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body           string            `yaml:"body,omitempty" json:"body,omitempty"`
	ContentType    string            `yaml:"content_type,omitempty" json:"content_type,omitempty"`
	ExpectStatus   int               `yaml:"expect_status,omitempty" json:"expect_status,omitempty"`
	TimeoutSeconds int               `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
}

// Facts 为运行时无关事实，容器编排阶段原样复用。
type Facts struct {
	Ports        []Port       `yaml:"ports" json:"ports"`
	Health       Health       `yaml:"health" json:"health"`
	DependsOn    []Dependency `yaml:"depends_on" json:"depends_on"`
	Migration    Migration    `yaml:"migration" json:"migration"`
	DataDirs     []string     `yaml:"data_dirs" json:"data_dirs"`
	Config       []ConfigFile `yaml:"config" json:"config"`
	StaticAssets string       `yaml:"static_assets" json:"static_assets"`
	// StaticSite 是 producer 服务声明的静态站点事实（单一事实源；Grail 把
	// 它展开成交付的 sites[]，Cupbearer 据此推导站点根与期望形态）。裸
	// static_assets 不产生站点——必须显式声明 static_site 才参与站点编排。
	StaticSite *StaticSiteFacts `yaml:"static_site,omitempty" json:"static_site,omitempty"`
	// Smoke 可选：部署后冒烟验证请求列表。健康探测只证明进程活着，
	// 冒烟用真实请求证明服务"真的在干活"。未声明的项目维持只看健康。
	Smoke []SmokeCheck `yaml:"smoke,omitempty" json:"smoke,omitempty"`
	// External 仅 kind=external 清单使用：可达性检查的主机。
	External *ExternalFacts `yaml:"external" json:"external"`
}

// SmokeCheck 描述一条部署后冒烟请求。
// 密钥值绝不写进 Manifest：头/体中只允许 ${secret:<name>} 引用，
// 由编排器从凭据文件的 smoke_secrets 解析；缺失即失败并报清楚。
type SmokeCheck struct {
	// Name 为检查名（报告与步骤记录用）；留空时按序号标记。
	Name   string `yaml:"name" json:"name"`
	Method string `yaml:"method" json:"method"` // 默认 GET
	// PortName 指定请求端口；留空时沿用 health.http.port_name。
	PortName string `yaml:"port_name" json:"port_name"`
	Path     string `yaml:"path" json:"path"`
	// Headers 为固定请求头；值可以是字面量或整值 ${secret:<name>} 引用。
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// Body 为可选请求体，支持内联 ${secret:<name>} 替换。
	Body string `yaml:"body,omitempty" json:"body,omitempty"`
	// ContentType 在带 Body 时生效，默认 application/json。
	ContentType string `yaml:"content_type,omitempty" json:"content_type,omitempty"`
	// ExpectStatus 为期望状态码，默认 200（允许 404 等确定性负结果）。
	ExpectStatus int `yaml:"expect_status" json:"expect_status"`
	// Assert 为可选响应体断言。
	Assert         SmokeAssert `yaml:"assert,omitempty" json:"assert,omitempty"`
	TimeoutSeconds int         `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"` // 默认 5
}

// SmokeAssert 是响应体断言（三个开关可组合）。
type SmokeAssert struct {
	// ExpectContentType 要求响应 Content-Type 的媒体类型与之相等
	//（忽略 ;charset 等参数，大小写不敏感）。用途：SPA 静态回退会对
	// 未知路径一律回 200 + text/html，伪造出"服务活着"的假象；
	// content-type 断言让冒烟能区分真实 JSON 端点与静态回退。
	ExpectContentType string `yaml:"expect_content_type,omitempty" json:"expect_content_type,omitempty"`
	// Contains 要求响应体包含该子串。
	Contains string `yaml:"contains,omitempty" json:"contains,omitempty"`
	// JSONField 要求响应为 JSON 且点路径字段存在（如 data.version）。
	JSONField string `yaml:"json_field,omitempty" json:"json_field,omitempty"`
	// JSONNotEmpty 要求点路径字段存在且非空（数组/对象/字符串非空，
	// 数值/布尔存在即视为非空，null 视为空）。
	JSONNotEmpty string `yaml:"json_not_empty,omitempty" json:"json_not_empty,omitempty"`
}

type ExternalFacts struct {
	Host string `yaml:"host" json:"host"`
}

// StaticSiteFacts 是 deploy-manifest.yaml 的 facts.static_site 块，字段名
// 与 Grail 侧 producerSiteFacts 逐一对齐（service_id/content_source/routing/
// index/probes）。环境归属字段（域名/install_root/TLS）只来自环境清单的
// sites 绑定，不在此声明。
type StaticSiteFacts struct {
	ServiceID     string            `yaml:"service_id" json:"service_id"`
	ContentSource string            `yaml:"content_source" json:"content_source"` // producer
	Routing       string            `yaml:"routing" json:"routing"`               // static（缺省）| spa
	Index         string            `yaml:"index" json:"index"`                   // 缺省 index.html
	Probes        []StaticSiteProbe `yaml:"probes" json:"probes"`
}

// StaticSiteProbe 是站点的一个验收探针。
type StaticSiteProbe struct {
	Path   string `yaml:"path" json:"path"`
	Status int    `yaml:"status" json:"status"`
	File   string `yaml:"file,omitempty" json:"file,omitempty"`
}

// RoutingOrDefault 返回生效的路由形态（缺省 static）。
func (s *StaticSiteFacts) RoutingOrDefault() string {
	if s == nil || s.Routing == "" {
		return "static"
	}
	return s.Routing
}

// IndexOrDefault 返回生效的索引文件（缺省 index.html）。
func (s *StaticSiteFacts) IndexOrDefault() string {
	if s == nil || s.Index == "" {
		return "index.html"
	}
	return s.Index
}

type Port struct {
	Name     string `yaml:"name" json:"name"`
	Port     int    `yaml:"port" json:"port"`
	Exposure string `yaml:"exposure" json:"exposure"` // public | loopback
}

type Health struct {
	HTTP *HTTPProbe `yaml:"http" json:"http"`
}

type HTTPProbe struct {
	PortName        string `yaml:"port_name" json:"port_name"`
	Path            string `yaml:"path" json:"path"`
	ExpectStatus    int    `yaml:"expect_status" json:"expect_status"`
	TimeoutSeconds  int    `yaml:"timeout_seconds" json:"timeout_seconds"`
	IntervalSeconds int    `yaml:"interval_seconds" json:"interval_seconds"`
	Retries         int    `yaml:"retries" json:"retries"`
}

type Dependency struct {
	Project string `yaml:"project" json:"project"`
	Kind    string `yaml:"kind" json:"kind"` // required | optional
}

type Migration struct {
	Mode string `yaml:"mode" json:"mode"` // auto_on_startup | manual | none
}

type ConfigFile struct {
	Path            string `yaml:"path" json:"path"`
	TemplateVersion string `yaml:"template_version" json:"template_version"`
}

// Baremetal 为裸金属执行方式。
type Baremetal struct {
	Process  ProcessSpec  `yaml:"process" json:"process"`
	Install  InstallSpec  `yaml:"install" json:"install"`
	Artifact ArtifactSpec `yaml:"artifact" json:"artifact"`
	// StateRoot 为显式指定的服务自有状态目录（规格 §10）：整棵树纳入部署恢复
	// 范围，服务往里面加文件不必改声明。路径相对安装根目录。
	StateRoot string `yaml:"state_root,omitempty" json:"state_root,omitempty"`
	// ProtectedPaths 声明交付物替换前必须备份的文件与目录（契约 1.19.0 / 规格 §3）：
	// 相对单元授权根（安装根目录）。声明即把这些路径纳入部署恢复范围；越界或与
	// Cupbearer 拥有的可执行文件重叠的声明在捕获前被拒绝。
	ProtectedPaths []string `yaml:"protected_paths,omitempty" json:"protected_paths,omitempty"`
	// Merge 是分阶段验收与延迟合并声明（契约 1.19.0 / 规格 §7）：声明
	// StagedState 即进入「验收不合并」语义。
	Merge MergeSpec `yaml:"merge,omitempty" json:"merge,omitempty"`
	// MaintenanceWindow 是单元自有的维护窗口声明（只读上报，Cupbearer 不排程）。
	MaintenanceWindow MaintenanceWindowSpec `yaml:"maintenance_window,omitempty" json:"maintenance_window,omitempty"`
	// Artifacts 让一个服务声明多个在册产物（契约 1.19.0 baremetal.artifacts[]：
	// 一个服务交付多个可执行文件，例如前端产物 + 后端产物）；按声明顺序，首个
	// 即 Artifact。只声明 artifact 时该数组为空——取包、激活、守卫与运行时目录
	// 逐字节不变（空配置行为不变）。
	Artifacts []ArtifactSpec `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`
}

// ArtifactRefs 返回该裸机项目在册的全部产物声明（契约 1.19.0）：声明了
// artifacts[] 就按声明顺序返回其条目；否则单数 artifact 有来源时返回其
// 单元素切片；两者都未声明（容器项目、清单尚未落产物）返回 nil。
func (b Baremetal) ArtifactRefs() []ArtifactSpec {
	if len(b.Artifacts) > 0 {
		return b.Artifacts
	}
	if b.Artifact.Source == "" {
		return nil
	}
	return []ArtifactSpec{b.Artifact}
}

// ForArtifactUnit 返回把裸机产物声明替换为附属单元条目的清单副本（契约 1.19.0
// baremetal.artifacts[]）：附属单元复用与主单元完全相同的取包链路，只把来源声明
// 与落盘文件名换成该单元。浅拷贝，只覆盖产物段；原清单不被修改。
func (m *Manifest) ForArtifactUnit(spec ArtifactSpec, name string) *Manifest {
	clone := *m
	artifact := spec
	// 单元标识已换成调用方决定的落盘文件名，副本里按主单元链路处理。
	artifact.Unit = ""
	clone.Baremetal.Artifact = artifact
	clone.Baremetal.Artifacts = nil
	clone.Baremetal.Install.BinaryName = name
	return &clone
}

// PrimaryArtifact 返回主单元的产物声明：单数 artifact 优先（保住 1.5.0 起
// artifact_source 的既有含义），只有数组声明时取首个条目；无在册产物返回零值。
func (b Baremetal) PrimaryArtifact() ArtifactSpec {
	if b.Artifact.Source != "" {
		return b.Artifact
	}
	if len(b.Artifacts) > 0 {
		return b.Artifacts[0]
	}
	return ArtifactSpec{}
}

// MergeSpec 声明候选运行写入的隔离状态目录与合并间隔。
type MergeSpec struct {
	// StagedState 是候选运行写入的隔离状态目录（相对安装根）；验收时封存成
	// Cupbearer 拥有的已接受状态，合并任务再把它并进受保护路径。
	StagedState string `yaml:"staged_state,omitempty" json:"staged_state,omitempty"`
	// DelaySeconds 是项目声明的合并间隔（0 = 不声明，交给操作员配置/五天缺省）。
	DelaySeconds int `yaml:"delay_seconds,omitempty" json:"delay_seconds,omitempty"`
	// BeforeRestart 表示该单元要在重启窗口内合并：无法保证在窗口内安全完成时
	// 报告为已接受待后续执行，而不是让运行失败（契约 merge_before_restart）。
	BeforeRestart bool `yaml:"before_restart,omitempty" json:"before_restart,omitempty"`
}

// MaintenanceWindowSpec 是维护窗口声明。时间戳接受 RFC3339，或按本机时区解释
// 的 "2006-01-02 15:04:05"。
type MaintenanceWindowSpec struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// StartAt / EndAt 划出受门控时段；任一端都可缺省（只限一端）。
	StartAt              string `yaml:"start_at,omitempty" json:"start_at,omitempty"`
	EndAt                string `yaml:"end_at,omitempty" json:"end_at,omitempty"`
	DurationLimitSeconds int    `yaml:"duration_limit_seconds,omitempty" json:"duration_limit_seconds,omitempty"`
	// Interval 是重复形状（once | daily | weekly | monthly | 自定义文本）。
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
}

// DeclaresStagedState 报告单元是否声明了隔离状态目录（验收不合并语义的前提）。
func (m *Manifest) DeclaresStagedState() bool {
	return m != nil && strings.TrimSpace(m.Baremetal.Merge.StagedState) != ""
}

// DeclaresProtectedPaths 报告该单元是否声明了受保护路径（快照步骤的前提）。
func (m *Manifest) DeclaresProtectedPaths() bool {
	return m != nil &&
		(len(m.Baremetal.ProtectedPaths) > 0 || strings.TrimSpace(m.Baremetal.StateRoot) != "")
}

type ProcessSpec struct {
	// Manager 声明该项目进程归谁管：
	//   tinyvisor — 编排器直接登记/重启/查状态；
	//   aapanel   — 宝塔面板管理。声明 baremetal.process.panel 且编排器开启
	//               panel_guard 时，经 ha_service_guard 守卫插件强校验重启；
	//               否则只读（foreign）；
	//   manual    — 人工管理，编排器只读（foreign）。
	Manager   string        `yaml:"manager" json:"manager"`
	Tinyvisor TinyvisorSpec `yaml:"tinyvisor" json:"tinyvisor"`
	// Panel 为 aapanel 路径的面板侧接线：**声明即纳管**。缺省时 manager=aapanel
	// 保持只读 foreign 语义；写成 `panel: {}` 即按默认值启用守卫重启。
	Panel *PanelSpec `yaml:"panel,omitempty" json:"panel,omitempty"`
}

// PanelSpec 描述 aaPanel 面板侧的进程归属，供 ha_service_guard 插件定位项目。
type PanelSpec struct {
	// ProjectName 面板「Go 项目」列表里的 project_name；留空时取清单项目名。
	ProjectName string `yaml:"project_name" json:"project_name"`
	// StartMode 插件拉起方式：panel（默认，复用面板启动器）| native。
	// 留空时取编排器 panel_guard.start_mode。
	StartMode string `yaml:"start_mode" json:"start_mode"`
}

type TinyvisorSpec struct {
	RestartPolicy string `yaml:"restart_policy" json:"restart_policy"` // never|always|unless-stopped|on-failure
	AutoStart     bool   `yaml:"auto_start" json:"auto_start"`
	// EnvFile 为可选的环境变量文件；启动脚本在 exec 前以 set -a 方式注入。
	EnvFile string `yaml:"env_file" json:"env_file"`
}

type InstallSpec struct {
	// Root 为部署根目录；releases/<service_version>/ 存放各版本产物，
	// current 软链指向生效版本。配置与数据在 release 目录之外。
	Root         string `yaml:"root" json:"root"`
	Layout       string `yaml:"layout" json:"layout"` // releases
	BinaryName   string `yaml:"binary_name" json:"binary_name"`
	KeepReleases int    `yaml:"keep_releases" json:"keep_releases"`
	// SharedData 声明共享数据目录（相对部署根）：不随版本升级重置的配置
	// 与数据（配置文件、地图、模组、运行数据）落在这里，releases/ 只放
	// 二进制。编排器部署时幂等创建该目录；版本切换与 prune 从不触碰它。
	// 声明后启动脚本以 env 注入 avalonhelper.basePath=<根>/<SharedData>
	// 绝对路径——带点变量名无法经 env_file 注入（shell 赋值语法不允许
	// 点号），只能由脚本内 env 命令直接设置。变量名当前为 Avalon 专有
	// （其 internal/util/file resolveBasePath 读取该键）；他服务如需共享
	// 数据目录，再泛化为按服务声明变量名。
	SharedData string `yaml:"shared_data" json:"shared_data"`
}

type ArtifactSpec struct {
	// Source 为产物来源：
	//   ci_release  — CI 构建后发布的 Release 资产（生产正路）；
	//   local_path  — 本机/挂载路径上的产物文件（隔离环境与本地验证）；
	//   grail       — Grail 产物分发上游（契约 1.4.0 引入）：签名清单 +
	//     规范 URL 取件，信任锚（根公钥）在凭据文件，绝不进清单。
	Source  string      `yaml:"source" json:"source"`
	Release ReleaseSpec `yaml:"release" json:"release"`
	// LocalPath 是 local_path 来源的产物文件位置。绝对路径按原样使用；
	// 相对路径相对**清单文件所在目录**（即该仓库的根目录）解析——例如
	// `build/avalon` 指 <仓库根>/build/avalon。这是单机编排约定：同机
	// 部署下相对路径足够，且不再把具体机器的绝对布局钉进清单。解析见
	// (*Manifest).ResolveLocalPath；校验和文件恒为同目录同名 + .sha256。
	LocalPath string `yaml:"local_path" json:"local_path"`
	// LocalVersions registers optional version-specific local artifacts. Paths
	// follow the same resolution and checksum rules as LocalPath.
	LocalVersions map[string]string `yaml:"local_versions,omitempty" json:"local_versions,omitempty"`
	// Grail 是 grail 来源的上游声明（MC-Contract grail.yaml）。
	Grail GrailSpec `yaml:"grail" json:"grail"`
	// Unit 是该产物所属的部署单元标识（契约 1.19.0 baremetal.artifacts[]）：
	// 一个单元一个可执行文件，空值表示项目的主单元。它同时决定附属单元在
	// 存储 release 目录里的落盘文件名（未声明 unit 时按来源推导，见 StageName）。
	Unit string `yaml:"unit,omitempty" json:"unit,omitempty"`
}

// StageName 返回该产物落进 release 目录时使用的文件名。主单元沿用
// baremetal.install.binary_name（由调用方决定）；附属单元按声明推导：显式
// unit 优先，其次 local_path 的 basename、ci_release 资产名的 basename、
// grail 项目名。无法推导时返回空串。
func (a ArtifactSpec) StageName() string {
	if a.Unit != "" {
		return a.Unit
	}
	switch a.Source {
	case "local_path":
		if a.LocalPath != "" {
			return filepath.Base(a.LocalPath)
		}
	case "ci_release":
		if a.Release.Asset != "" {
			return filepath.Base(a.Release.Asset)
		}
	case "grail":
		if a.Grail.Project != "" {
			return filepath.Base(a.Grail.Project)
		}
	}
	return ""
}

// GrailSpec 声明 Grail 上游：base_url + project + channel (+version/platform)。
// 版本号是不透明标识符：Cupbearer 只取 latest（由 Grail 解析）或显式钉住，
// 绝不解析或比较版本号数字（成熟度只看渠道）。
type GrailSpec struct {
	BaseURL  string `yaml:"base_url" json:"base_url"`
	Project  string `yaml:"project" json:"project"`
	Channel  string `yaml:"channel" json:"channel"`   // release | candidate | ci
	Version  string `yaml:"version" json:"version"`   // 空 = latest；否则显式钉住
	Platform string `yaml:"platform" json:"platform"` // 空 = linux-amd64
}

// ResolveLocalPath 返回 local_path 来源产物的可用路径：绝对路径原样
// 返回；相对路径相对清单装载来源目录（仓库根）解析，不依赖进程工作
// 目录。清单非经文件装载（SourcePath 为空）且为相对路径时，退化为
// 相对进程工作目录（保持历史行为）。
func (m *Manifest) ResolveLocalPath() string {
	return m.ResolveArtifactLocalPath(m.Baremetal.Artifact)
}

// ResolveArtifactLocalPath 与 ResolveLocalPath 同一套规则，但作用于
// baremetal.artifacts[] 的任意条目（多产物时每条各自解析本地路径）。
func (m *Manifest) ResolveArtifactLocalPath(a ArtifactSpec) string {
	p := a.LocalPath
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if m.SourcePath == "" {
		return p
	}
	return filepath.Join(filepath.Dir(m.SourcePath), p)
}

// ResolveHookScript 将清单中的脚本相对路径锚定到清单所在目录。
func (m *Manifest) ResolveHookScript(script string) (string, error) {
	if m.SourcePath == "" {
		return "", fmt.Errorf("hook script requires a file-backed manifest source path")
	}
	clean := filepath.Clean(script)
	if script == "" || filepath.IsAbs(script) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("hook script %q must be a non-empty relative path inside the manifest directory", script)
	}
	return filepath.Join(filepath.Dir(m.SourcePath), clean), nil
}

// ReleaseSpec 描述 CI 发布资产位置。资产命名硬约定：
// <项目名>-linux-amd64 与 <项目名>-linux-amd64.sha256 双资产；
// asset / checksum_asset 留空时按该约定从 project 名推导。
type ReleaseSpec struct {
	Repo          string `yaml:"repo" json:"repo"`
	Tag           string `yaml:"tag" json:"tag"` // 支持 {service_version} 占位
	Asset         string `yaml:"asset" json:"asset"`
	ChecksumAsset string `yaml:"checksum_asset" json:"checksum_asset"`
}

// Container 是容器运行时的执行声明（2026-11-08 容器阶段启用）。
// 与 Baremetal 段共存于清单，由顶层 runtime 选择器决定生效形态。
type Container struct {
	// Enabled 已退役：冻结期的历史字段，现存清单均为 false。新清单用
	// 顶层 runtime 选择器；设为 true 会被校验拒绝并指向新写法。
	Enabled bool         `yaml:"enabled" json:"enabled"`
	Image   ImageSpec    `yaml:"image" json:"image"`
	Volumes []VolumeSpec `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	// ContainerPorts 可选：容器内监听口与 facts.ports 不一致时按端口名
	// 覆盖（宿主侧发布口仍取 facts.ports / overrides.ports）。
	ContainerPorts map[string]int `yaml:"container_ports,omitempty" json:"container_ports,omitempty"`
}

// ImageSpec 声明容器镜像来源。三态：
//   - build — 本地构建（隔离环境/开发正路）：context 相对仓库根；
//   - local_image — docker-save 压缩包（镜像版 local_path），
//     旁路 <local_path>.sha256 校验，与裸金属产物同约定；
//   - registry — 仓库拉取（生产正路）：凭据走凭据文件，绝不进清单；
//     本轮只有 schema 与校验，运行时未实现鉴权拉取（会如实报未实现）。
type ImageSpec struct {
	Source     string `yaml:"source" json:"source"` // build | local_image | registry
	Context    string `yaml:"context,omitempty" json:"context,omitempty"`
	Dockerfile string `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	LocalPath  string `yaml:"local_path,omitempty" json:"local_path,omitempty"`
	Repo       string `yaml:"repo,omitempty" json:"repo,omitempty"`
	Tag        string `yaml:"tag,omitempty" json:"tag,omitempty"` // 支持 {service_version} 占位
	// Digest 是镜像的不可变内容摘要（sha256:<64hex>）。source=registry 时
	// 声明了 Digest 即以其为准——tag 可重打移动，digest 不会撒谎；Tag 仅作
	// 可读别名并列。格式非法会被校验拒绝。
	Digest string `yaml:"digest,omitempty" json:"digest,omitempty"`
}

// VolumeSpec 是一条卷映射：宿主侧 <容器根>/<HostRelative> → 容器内 Container。
// 卷在镜像之外，版本升级（换镜像）不触碰——与裸金属 shared_data 同语义。
type VolumeSpec struct {
	Container    string `yaml:"container" json:"container"`
	HostRelative string `yaml:"host_relative" json:"host_relative"`
}

// PluginSpec 描述插件型产物（装进别人进程的东西，如 Velocity/Bukkit 插件
// jar）与它的安装目标。与 service 的本质区别：插件没有自己的进程与端口，
// 因此不声明 facts.health/ports，也不走版本目录+软链的部署流水线——
// 本阶段编排器只登记与校验这类条目，安装仍由目标运行时一侧完成。
type PluginSpec struct {
	// Runtime 为承载插件的目标运行时（自由描述，如 "velocity-proxy"、
	// "bukkit-server"）。目标运行时当前不在编排体系内时这是唯一表达。
	Runtime string `yaml:"runtime" json:"runtime"`
	// TargetProject 可选：目标运行时本身是编排体系内的项目时填其项目名
	//（必须在聚合清单中存在）；目标不在体系内（如生态外的 Velocity 代理、
	// 第三方 MC 服务器）时留空，只以 Runtime 描述。
	TargetProject string `yaml:"target_project,omitempty" json:"target_project,omitempty"`
	// PluginsDir 为插件产物放入的目录（相对目标运行时的工作目录，如 "plugins"）。
	PluginsDir string `yaml:"plugins_dir" json:"plugins_dir"`
	// Artifact 为插件产物本身（jar 等）。与裸金属产物同约定：
	// local_path 来源要求同名 .sha256 旁路随产物一起交付。
	Artifact ArtifactSpec `yaml:"artifact" json:"artifact"`
}

// IsExternal 报告该清单是否为外部依赖（无进程、只做可达性检查）。
func (m *Manifest) IsExternal() bool {
	return m.Kind == "external"
}

// IsPlugin 报告该清单是否为插件型产物（装进别人进程、无自身健康面）。
func (m *Manifest) IsPlugin() bool {
	return m.Kind == "plugin"
}

// IsStaticSite 报告该清单是否为静态站点条目（无进程、无产物安装语义）。
func (m *Manifest) IsStaticSite() bool {
	return m.Kind == "static_site"
}

// PanelManaged 报告该项目是否走 aaPanel 守卫重启路径：manager=aapanel 且
// 声明了 baremetal.process.panel（声明即纳管，可经编排覆盖注入）。
// 为 false 时 aapanel 仍是只读 foreign，编排器绝不触碰其进程。
func (m *Manifest) PanelManaged() bool {
	return m.Runtime != "container" &&
		m.Baremetal.Process.Manager == "aapanel" &&
		m.Baremetal.Process.Panel != nil
}

// PanelProjectName 返回守卫插件使用的面板「Go 项目」名（缺省取清单项目名）。
func (m *Manifest) PanelProjectName() string {
	if m.Baremetal.Process.Panel != nil && m.Baremetal.Process.Panel.ProjectName != "" {
		return m.Baremetal.Process.Panel.ProjectName
	}
	return m.Project
}

// LoadFile 读取并解析单个清单文件（不做跨清单校验）。
// 装载即拦截疑似凭据：注释与约定拦不住人，这里做代码级兜底。
func LoadFile(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err == nil {
		if hits := scanCredentials("", raw); len(hits) > 0 {
			return nil, fmt.Errorf("%s: 清单疑似含凭据（凭据值绝不进清单，走凭据文件与 ${secret:<name>} 引用）: %s",
				path, strings.Join(hits, "; "))
		}
	}

	if m.Kind == "" {
		m.Kind = "service"
	}
	m.SourcePath = path
	return &m, nil
}

var (
	// credentialKeyRe 命中即视为凭据类键名：其字面值必须只是 ${secret:<name>} 引用。
	credentialKeyRe = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key)`)
	// credentialValueRes 是常见凭据形态的值特征（与键名无关，全文扫描）。
	credentialValueRes = []*regexp.Regexp{
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`\b(ghp|gho|ghs|ghu|github_pat)_[A-Za-z0-9]{16,}\b`),            // GitHub 令牌族
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),                                         // AWS access key
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), // JWT
		regexp.MustCompile(`^[0-9a-fA-F]{48,}$`),                                           // 长十六进制串
		regexp.MustCompile(`^[A-Za-z0-9+]{48,}={0,2}$`),                                    // 长 base64 串
	}
	credentialSecretRefRe = regexp.MustCompile(`^\$\{secret:[A-Za-z0-9_-]+\}$`)
	credentialBraceRe     = regexp.MustCompile(`\$\{[^}]*\}`)
)

// scanCredentials 递归扫描清单原始结构，返回疑似凭据的位置说明。
// 规则：凭据类键名带字面值（非 ${secret:...} 引用）报错；任意位置的
// 值命中常见凭据形态报错；任何 ${...} 占位必须是完整 ${secret:<name>}。
func scanCredentials(prefix string, node interface{}) []string {
	var hits []string
	switch v := node.(type) {
	case map[string]interface{}:
		for k, child := range v {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			if s, ok := child.(string); ok && credentialKeyRe.MatchString(k) && s != "" && !credentialSecretRefRe.MatchString(s) {
				hits = append(hits, key+" 为凭据类键名且带字面值")
			}
			hits = append(hits, scanCredentials(key, child)...)
		}
	case []interface{}:
		for i, child := range v {
			hits = append(hits, scanCredentials(fmt.Sprintf("%s[%d]", prefix, i), child)...)
		}
	case string:
		for _, re := range credentialValueRes {
			if re.MatchString(v) {
				hits = append(hits, prefix+" 值形似凭据")
				break
			}
		}
		for _, tok := range credentialBraceRe.FindAllString(v, -1) {
			if !credentialSecretRefRe.MatchString(tok) {
				hits = append(hits, prefix+" 含非法占位符 "+tok+"（只允许 ${secret:<name>}）")
			}
		}
	}
	return hits
}

// excludedRepoDirs 是扫描时默认排除的候选目录名：构建产物与临时目录。
// 隐藏目录（以 . 开头，含 .trae/.git 及其 worktrees）另行按前缀排除。
// 排除只是第一道筛子；真正的兜底是重名确定性取舍（见 LoadAggregate）——
// 部署链路不得依赖"目录里恰好没有干扰副本"。
var excludedRepoDirs = map[string]bool{
	"build": true, "dist": true, "out": true, "target": true,
	"tmp": true, "temp": true, "node_modules": true, "vendor": true,
}

// DuplicateGroup 记录同一项目名出现多份清单时的取舍结果。
type DuplicateGroup struct {
	Project string   `json:"project"`
	Kept    string   `json:"kept"`    // 取胜清单的 SourcePath
	Ignored []string `json:"ignored"` // 被忽略副本的 SourcePath（按装载顺序）
}

// LoadAggregate 从扫描根、外部清单目录与导入清单目录装载清单，并按确定性规则解决重名。
// scanRoots 下按 <root>/<repo>/deploy-manifest.yaml 规则查找；
// externalDir 与 importedDir 下装载全部 *.yaml。
//
// 重名取舍规则（确定性，不依赖目录现场）：
//  1. 装载顺序 = scan_roots 配置顺序（同一根内按目录名排序）→ 外部清单目录 → 导入清单目录；
//  2. 同名项目先装载者取胜，其余副本不进生效列表，记入 DuplicateGroup；
//  3. 隐藏目录与 excludedRepoDirs 中的目录不作为仓库候选。
//
// 重名本身不是错误：并行 worktree、检出副本都会造成重名，硬阻断会让
// "开个分支干活"瘫痪整条部署链路。需要严格语义（重名即失败）时，由
// 调用方依据返回的 DuplicateGroup 拒绝（编排器 strict_project_names 开关）。
// 返回去重后的生效清单、重名取舍记录与逐项装载错误。
func LoadAggregate(scanRoots []string, externalDir, importedDir string) ([]*Manifest, []DuplicateGroup, []error) {
	var manifests []*Manifest
	var dups []DuplicateGroup
	var errs []error
	keptIdx := make(map[string]int)  // project -> 取胜者在 manifests 的下标
	groupIdx := make(map[string]int) // project -> dups 下标

	register := func(m *Manifest) {
		if m.Project == "" {
			manifests = append(manifests, m) // 空项目名由校验报错
			return
		}
		if _, seen := keptIdx[m.Project]; !seen {
			keptIdx[m.Project] = len(manifests)
			manifests = append(manifests, m)
			return
		}
		gi, ok := groupIdx[m.Project]
		if !ok {
			dups = append(dups, DuplicateGroup{
				Project: m.Project,
				Kept:    manifests[keptIdx[m.Project]].SourcePath,
			})
			gi = len(dups) - 1
			groupIdx[m.Project] = gi
		}
		dups[gi].Ignored = append(dups[gi].Ignored, m.SourcePath)
	}

	for _, root := range scanRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			errs = append(errs, fmt.Errorf("scan root %s: %w", root, err))
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if name := e.Name(); strings.HasPrefix(name, ".") || excludedRepoDirs[name] {
				continue
			}
			path := filepath.Join(root, e.Name(), FileName)
			if _, err := os.Stat(path); err != nil {
				continue
			}
			m, err := LoadFile(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			register(m)
		}
	}

	loadDir := func(dir, label string) {
		if dir == "" {
			return
		}
		pattern := filepath.Join(dir, "*.yaml")
		files, err := filepath.Glob(pattern)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", label, dir, err))
			return
		}
		sort.Strings(files)
		for _, path := range files {
			m, err := LoadFile(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			register(m)
		}
	}

	loadDir(externalDir, "external manifests")
	loadDir(importedDir, "imported manifests")

	return manifests, dups, errs
}
