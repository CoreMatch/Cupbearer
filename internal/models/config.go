package models

type Config struct {
	Version       string              `yaml:"version" json:"version"`
	Server        ServerConfig        `yaml:"server" json:"server"`
	Storage       StorageConfig       `yaml:"storage" json:"storage"`
	Manifest      ManifestConfig      `yaml:"manifest" json:"manifest"`
	Orchestration OrchestrationConfig `yaml:"orchestration" json:"orchestration"`
	Distribution  DistributionConfig  `yaml:"distribution,omitempty" json:"distribution,omitempty"`
	// WebUI 描述 Cupbearer 对运维面板（Cupbearer-WebUI）的自动拉起与监督
	//（config v3 引入，时名 maintenance_view；零值 = 全部默认，
	// 行为见 internal/webuimanager。旧键由 config.Load 内存别名映射）。
	WebUI WebUIConfig `yaml:"webui" json:"webui"`
}

// DistributionConfig opts the main process into running the Grail listener.
type DistributionConfig struct {
	// Nil keeps existing --distribution-config launches working.
	Enabled         *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ConfigPath      string `yaml:"config_path,omitempty" json:"config_path,omitempty"`
	CredentialsPath string `yaml:"credentials_path,omitempty" json:"credentials_path,omitempty"`
}

// WebUIConfig 自动拉起运维面板的配置。
// Enabled 为 nil 时按启用处理（默认自动拉起；找不到二进制只告警不致命）。
type WebUIConfig struct {
	Enabled    *bool  `yaml:"enabled" json:"enabled,omitempty"`
	BinaryPath string `yaml:"binary_path" json:"binary_path"` // 空 = 自动探测
	Listen     string `yaml:"listen" json:"listen"`           // 默认 127.0.0.1:2771
	WorkDir    string `yaml:"work_dir" json:"work_dir"`       // 默认 ./data/webui
}

// WebUIEnabled 报告是否启用面板自动拉起（nil = 启用）。
func (c *Config) WebUIEnabled() bool {
	return c.WebUI.Enabled == nil || *c.WebUI.Enabled
}

type ServerConfig struct {
	Listen string `yaml:"listen" json:"listen"`
}

type StorageConfig struct {
	ArtifactsRoot string `yaml:"artifacts_root" json:"artifacts_root"`
}

type ManifestConfig struct {
	Path string `yaml:"path" json:"path"`
}

// OrchestrationConfig 描述 Cupbearer 作为裸金属编排器的运行参数。
// 零值（enabled=false）时编排能力整体关闭，服务行为与纯下发模式完全一致。
type OrchestrationConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ScanRoots 为同级检出目录列表，编排器扫描 <root>/<repo>/deploy-manifest.yaml。
	ScanRoots []string `yaml:"scan_roots" json:"scan_roots"`
	// DeploymentRoots 为运行时部署根目录列表，发现器只扫描其直接子目录。
	DeploymentRoots []string `yaml:"deployment_roots" json:"deployment_roots"`
	// ImportedManifests 存放发现后确认导入的只读项目清单；留空时取
	// <state_dir>/imported-manifests。
	ImportedManifests string `yaml:"imported_manifests" json:"imported_manifests"`
	// ExternalManifests 目录存放无仓库归属的依赖声明（如 mysql/redis），*.yaml。
	ExternalManifests string `yaml:"external_manifests" json:"external_manifests"`
	// StateDir 存放运行状态与运行记录（续跑依据）。默认 <data>/deploy。
	StateDir string `yaml:"state_dir" json:"state_dir"`
	// ProbeHost 为健康探测目标主机；编排器与被部署服务同机，默认 127.0.0.1。
	ProbeHost string                `yaml:"probe_host" json:"probe_host"`
	Tinyvisor TinyvisorTargetConfig `yaml:"tinyvisor" json:"tinyvisor"`
	// CredentialsPath 指向本地凭据文件（0600，不进仓库）：
	// tinyvisor_api_key / deploy_token / github_token。
	CredentialsPath string `yaml:"credentials_path" json:"credentials_path"`
	// Overrides 按部署上下文覆盖单个项目的执行参数（如本地验证环境
	// 把 manager 覆盖为 tinyvisor、install_root 指向本地目录）。
	// 生产上下文不做任何覆盖。
	Overrides map[string]ProjectOverride `yaml:"overrides" json:"overrides"`
	// StrictProjectNames 为 true 时项目清单重名按校验失败处理（拒绝运行）；
	// 默认 false：重名按装载顺序取第一个并记警告（并行 worktree 常态）。
	StrictProjectNames bool `yaml:"strict_project_names" json:"strict_project_names"`
	// Container 为容器运行时的全局参数（仅对 runtime=container 项目生效）。
	Container ContainerRuntimeConfig `yaml:"container" json:"container"`
	// PanelGuard 为 aaPanel 守卫插件（ha_service_guard）的调用参数。启用后
	// manager=aapanel 且清单声明 baremetal.process.panel 的项目不再只读：
	// 编排器经本机 CLI 强校验重启。零值（enabled=false）保持旧的 foreign 语义。
	PanelGuard PanelGuardConfig `yaml:"panel_guard" json:"panel_guard"`
	// Delivery 为交付版本（交付记录）的发现与处置策略。零值
	//（upstream_base_url 为空）= 不轮询、不发现，行为与今天完全一致。
	Delivery DeliveryConfig `yaml:"delivery" json:"delivery"`
	// BaremetalBackend 按部署目标选择裸机部署的存储后端（契约 1.19.0 §11）：
	// 键为项目名或 "*"（全局缺省），值取契约 StorageBackend 词表。留空 =
	// ordinary_dir。本期只实装 ordinary_dir，选中未实装后端由 preflight
	// 以 unsupported 阻断，不静默替换。
	BaremetalBackend map[string]string `yaml:"baremetal_backend,omitempty" json:"baremetal_backend,omitempty"`
	// Retention 是基线快照的保留策略（契约 1.19.0 §10 / RetentionUsage）。零值
	// 取内置缺省：已收口基线 24h 过期、每单元至多 3 个 eligible、字节帽不限。
	// 被失败运行恢复 / 待合并 / 在飞事务 / 下载钉住的基线不受这些上限驱逐。
	Retention SnapshotRetentionConfig `yaml:"retention,omitempty" json:"retention,omitempty"`
	// Merge 是延迟合并间隔的操作员层配置（契约 1.19.0 MergeIntervalView：
	// `user` 层）。零值 = 不覆盖，按项目声明或五天缺省解析。
	Merge MergeConfig `yaml:"merge,omitempty" json:"merge,omitempty"`
	// Limits 是编排运行面的操作员上限（契约 1.19.0 DeployOrchestrationLimits）。
	// 零值取内置缺省（单次运行至多 500 个部署目标）。
	Limits LimitsConfig `yaml:"limits,omitempty" json:"limits,omitempty"`
}

// LimitsConfig 是 orchestration.limits。
type LimitsConfig struct {
	// MaxBatch 是一次运行可纳入的部署目标上限；0 = 内置缺省 500。
	// 超范围在生成运行 ID、写日志或改状态之前按 400 拒绝
	//（稳定码 run_batch_too_large）。
	MaxBatch int `yaml:"max_batch,omitempty" json:"max_batch,omitempty"`
}

// MergeConfig 是操作员层的延迟合并配置。
type MergeConfig struct {
	// IntervalSeconds 是该部署目标的合并等待（契约 user_override_seconds）；
	// 0 = 操作员不声明，项目更长的值仍生效，五天兜底。
	IntervalSeconds int `yaml:"interval_seconds,omitempty" json:"interval_seconds,omitempty"`
	// Targets 按项目名覆盖更长的等待（键为项目名，值为秒）。
	Targets map[string]int `yaml:"targets,omitempty" json:"targets,omitempty"`
	// AllowShorterProjects 允许项目声明比操作员更短的间隔生效（契约
	// MergeIntervalView 说明：默认不允许，项目只能延长）。
	AllowShorterProjects bool `yaml:"allow_shorter_projects,omitempty" json:"allow_shorter_projects,omitempty"`
}

// SnapshotRetentionConfig 是快照保留上限（0/空 = 用内置缺省，不是「关闭」）。
type SnapshotRetentionConfig struct {
	// AgeHours 是「不再被需要」之后保留的小时数（默认 24）。
	AgeHours int `yaml:"age_hours,omitempty" json:"age_hours,omitempty"`
	// MaxEligible 是每单元保留的 eligible 基线数上限（默认 3）。
	MaxEligible int `yaml:"max_eligible,omitempty" json:"max_eligible,omitempty"`
	// OperatorBytes 是整机（操作员级）eligible 字节帽。
	OperatorBytes int64 `yaml:"operator_bytes,omitempty" json:"operator_bytes,omitempty"`
	// ProjectBytes 按项目名设 eligible 字节帽。
	ProjectBytes map[string]int64 `yaml:"project_bytes,omitempty" json:"project_bytes,omitempty"`
}

// DeliveryConfig 描述本实例如何从 Grail 上游发现交付记录并决定其处置。
// 凭据（读令牌、根公钥）一律来自凭据文件，绝不进配置。
type DeliveryConfig struct {
	// UpstreamBaseURL 是提供 /v1/deliveries 的 Grail 节点（原站或镜像）。
	// 空 = 不发现交付记录（路由仍在，返回空列表）。
	UpstreamBaseURL string `yaml:"upstream_base_url" json:"upstream_base_url"`
	// PollIntervalSeconds 是发现轮询间隔；0 取默认 60 秒。
	PollIntervalSeconds int `yaml:"poll_interval_seconds" json:"poll_interval_seconds"`
	// StateDir 存放交付记录、发现游标与执行记录；留空取
	// <orchestration.state_dir>/deliveries。
	StateDir string `yaml:"state_dir" json:"state_dir"`
	// BaselineDir 存放"最近一次成功应用的交付"基线证据；留空取 StateDir。
	BaselineDir string `yaml:"baseline_dir" json:"baseline_dir"`
	// TrustedIssuers 是允许的 issuer 白名单；空 = 不限制（根密钥已背书）。
	// 命中白名单外的交付一律 rejected 并记录理由，绝不静默忽略。
	TrustedIssuers []string `yaml:"trusted_issuers" json:"trusted_issuers"`
	// Environments 是允许的环境白名单；空 = 不限制。
	Environments []string `yaml:"environments" json:"environments"`
	// Rules 按声明顺序匹配，首条命中者决定处置；无规则命中时为 register-only。
	Rules []DeliveryRule `yaml:"rules" json:"rules"`
	// SiteRules 按声明顺序匹配站点处置；无命中即阻断（fail-closed：站点是
	// 公网入口，未声明的站点变更一律不执行，与服务规则的 register-only 不同）。
	SiteRules []SiteRule `yaml:"site_rules" json:"site_rules"`
}

// DeliveryRule 是一条交付处置规则。空字段 = 不约束该维度。
// 服务级维度（channel、project_group）要求交付内**全部**服务都满足，
// 变更类（change_class）要求覆盖交付声明的**全部** change_scope：
// 宁严勿松，规则命中即代表整份交付都在它的语义之内。
type DeliveryRule struct {
	Name         string   `yaml:"name" json:"name"`
	Environment  string   `yaml:"environment" json:"environment"`
	Channel      string   `yaml:"channel" json:"channel"`
	ProjectGroup string   `yaml:"project_group" json:"project_group"`
	Issuer       string   `yaml:"issuer" json:"issuer"`
	ChangeClass  []string `yaml:"change_class" json:"change_class"`
	// Decision 取值：auto-apply | preview-pending-approval | register-only。
	Decision string `yaml:"decision" json:"decision"`
}

// SiteRule 是一条站点处置规则。空字段 = 不约束该维度；decision 取值与
// 服务规则一致（auto-apply | preview-pending-approval | register-only）。
type SiteRule struct {
	Name          string `yaml:"name" json:"name"`
	Environment   string `yaml:"environment" json:"environment"`
	Issuer        string `yaml:"issuer" json:"issuer"`
	ServiceID     string `yaml:"service_id" json:"service_id"`
	Manager       string `yaml:"manager" json:"manager"`
	Server        string `yaml:"server" json:"server"`
	Intent        string `yaml:"intent" json:"intent"`
	ContentSource string `yaml:"content_source" json:"content_source"`
	Decision      string `yaml:"decision" json:"decision"`
}

// PanelGuardConfig 描述如何调用面板守卫插件。插件只接受 CLI 调用，
// 编排器与面板必须同机（HTTP 签名模式默认关闭）。
type PanelGuardConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// PythonBin 面板自带解释器，留空取 /www/server/panel/pyenv/bin/python。
	PythonBin string `yaml:"python_bin" json:"python_bin"`
	// PluginDir 插件安装目录，留空取
	// /www/server/panel/plugin/ha_service_guard。
	PluginDir string `yaml:"plugin_dir" json:"plugin_dir"`
	// ConfigPath 插件自身配置文件（可选，透传 cli.py --config）。
	ConfigPath string `yaml:"config_path" json:"config_path"`
	// StartMode 默认拉起方式：panel（默认，复用面板启动器）| native。
	// 清单里 baremetal.process.panel.start_mode 按项目覆盖。
	StartMode string `yaml:"start_mode" json:"start_mode"`
	// TimeoutSeconds 单次 CLI 调用超时；0 取客户端默认（120s）。
	TimeoutSeconds int `yaml:"timeout_seconds" json:"timeout_seconds"`
	// Provision lists the projects that Cupbearer may create as native panel Go projects.
	Provision map[string]PanelProjectConfig `yaml:"provision" json:"provision"`
}

// PanelProjectConfig describes the panel-facing settings for a local installation.
type PanelProjectConfig struct {
	Port    int      `yaml:"port" json:"port"`
	Domains []string `yaml:"domains" json:"domains"`
}

// ContainerRuntimeConfig 描述如何连接容器运行时。
type ContainerRuntimeConfig struct {
	// DockerHost 指定 docker 端点（如 unix:///run/user/1000/docker.sock）。
	// 留空时按序探测：环境变量 DOCKER_HOST → $XDG_RUNTIME_DIR/docker.sock
	// （rootless 用户单元，非特权验证的默认形态）→ /var/run/docker.sock。
	DockerHost string `yaml:"docker_host" json:"docker_host"`
	// OrphanPolicy 处置带本编排器标签但清单中已不存在的项目容器：
	// report（默认，只报不删）| remove。
	OrphanPolicy string `yaml:"orphan_policy" json:"orphan_policy"`
	// ComposeFile 是容器路径"一键触发"使用的平台 compose 模板位置
	//（相对路径按进程工作目录解析）。模板承载 env/配置模板等整套接线，
	// 触发时编排器按清单里已发布的镜像引用生成 override 叠加其上。
	// 留空时默认 deploy/docker-compose.yml。
	ComposeFile string `yaml:"compose_file" json:"compose_file"`
}

type TinyvisorTargetConfig struct {
	URL string `yaml:"url" json:"url"`
}

// GrailArtifactOverride selects the source for one installation.
type GrailArtifactOverride struct {
	BaseURL  string `yaml:"base_url" json:"base_url"`
	Project  string `yaml:"project" json:"project"`
	Channel  string `yaml:"channel" json:"channel"`
	Version  string `yaml:"version" json:"version"`
	Platform string `yaml:"platform" json:"platform"`
}

type ProjectOverride struct {
	// Runtime 覆盖清单的 runtime 选择器（如生产裸金属、隔离环境容器）。
	Runtime     string `yaml:"runtime,omitempty" json:"runtime,omitempty"`
	Manager     string `yaml:"manager,omitempty" json:"manager,omitempty"`
	InstallRoot string `yaml:"install_root,omitempty" json:"install_root,omitempty"`
	// HealthPort 覆盖健康探测端口（本地验证用独立端口，不改生产 Manifest）。
	// 0 表示不覆盖，沿用 facts.ports 声明。
	HealthPort int `yaml:"health_port,omitempty" json:"health_port,omitempty"`
	// Ports 按端口名重映射声明端口（隔离环境绕开本机已被占用的端口）。
	// 作用于 preflight 的端口占用检查；健康探测/冒烟的目标端口仍由
	// HealthPort 控制。未列出的端口名沿用 facts.ports 声明。
	Ports map[string]int `yaml:"ports,omitempty" json:"ports,omitempty"`
	// ServiceVersion 覆盖目标版本（部署上下文相关：仓库 Manifest 记录现状，
	// 本地验证上下文在此声明要部署的版本）。空表示沿用 Manifest。
	ServiceVersion string `yaml:"service_version,omitempty" json:"service_version,omitempty"`
	// ArtifactLocalPath 覆盖 local_path 产物位置（随版本一起按上下文切换）。
	ArtifactLocalPath string `yaml:"artifact_local_path,omitempty" json:"artifact_local_path,omitempty"`
	// ArtifactGrail selects a signed source for this installation.
	ArtifactGrail *GrailArtifactOverride `yaml:"artifact_grail,omitempty" json:"artifact_grail,omitempty"`
	// PanelManaged 把该项目视为 aaPanel 守卫纳管（配合 Manager: aapanel）：
	// 等价于在仓库清单里声明 baremetal.process.panel，用于清单不可改或
	// 部署上下文才确定的场景。false 表示沿用清单声明。
	PanelManaged bool `yaml:"panel_managed,omitempty" json:"panel_managed,omitempty"`
	// PanelProject 覆盖面板「Go 项目」名，留空取清单项目名。
	PanelProject string `yaml:"panel_project,omitempty" json:"panel_project,omitempty"`
	// PanelStartMode 覆盖守卫拉起方式（panel|native）。
	PanelStartMode string `yaml:"panel_start_mode,omitempty" json:"panel_start_mode,omitempty"`
}

func DefaultConfig() *Config {
	return &Config{
		Version: "1",
		Server: ServerConfig{
			Listen: ":2700",
		},
		Storage: StorageConfig{
			ArtifactsRoot: "./data/artifacts",
		},
		Manifest: ManifestConfig{
			Path: "./data/manifest.json",
		},
	}
}
