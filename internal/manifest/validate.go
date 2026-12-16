package manifest

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"HA-Cupbearer/internal/models"
)

var (
	validGroups     = map[string]bool{"infra": true, "core": true, "satellite": true, "build": true, "ops": true, "game": true, "edge": true, "web": true}
	validManagers   = map[string]bool{"tinyvisor": true, "aapanel": true, "manual": true}
	validPolicies   = map[string]bool{"never": true, "always": true, "unless-stopped": true, "on-failure": true}
	validSources    = map[string]bool{"ci_release": true, "local_path": true, "grail": true}
	validGrailChan  = map[string]bool{"release": true, "candidate": true, "ci": true}
	projectNameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	binaryNameRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	grailPlatformRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	versionTokenRe  = regexp.MustCompile(`\{service_version\}`)
	// smokeSecretRefRe 匹配 ${secret:<name>} 引用；冒烟请求中凡出现 ${...}
	// 必须是该形态，密钥值本身绝不进 Manifest。
	smokeSecretRefRe  = regexp.MustCompile(`^\$\{secret:[A-Za-z0-9_-]+\}$`)
	smokeSecretAnyRe  = regexp.MustCompile(`\$\{secret:[A-Za-z0-9_-]+\}`)
	smokeBraceTokenRe = regexp.MustCompile(`\$\{[^}]*\}`)
	validSmokeMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "DELETE": true}
	validHookMethods  = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}
	hookEnvNameRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hookHeaderNameRe  = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

	// validImageSources 是 container.image.source 的合法取值。
	validImageSources = map[string]bool{"build": true, "local_image": true, "registry": true}
	// imageDigestRe 是镜像内容摘要的合法形态（不可变引用）。
	imageDigestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// Report 是一次聚合校验的结果。Errors 为空即可执行（OK）；
// Warnings 只提示不阻断。
//
// i18n 兼容扩展：Errors/Warnings 原文不动（中文，参数已代入）；
// ErrorMessages/WarningMessages 为伴生结构化数组，与各自字符串数组
// 按下标对齐（经 helper 注入的条目均带 code+params；外部直接 append
// 进 Errors/Warnings 的条目不在两个伴生数组中留下空洞——伴生数组
// 只收录经 addf/addwf/AddError/AddWarning 注入的条目，消费端按
// code 查字典、缺登记回退 text）。
type Report struct {
	Errors          []string         `json:"errors"`
	Warnings        []string         `json:"warnings"`
	ErrorMessages   []models.Message `json:"error_messages,omitempty"`
	WarningMessages []models.Message `json:"warning_messages,omitempty"`
	Manifests       []*Manifest      `json:"-"`
}

func (r *Report) OK() bool { return len(r.Errors) == 0 }

// ps 从交替的 key/value 构造字典插值参数表。
func ps(kv ...interface{}) map[string]interface{} {
	m := make(map[string]interface{}, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

// addf 记录一条错误：text 是格式化后的中文原文（与旧 Errors 完全一致），
// code 是稳定的 snake_case 字典键（validate_ 前缀），params 是代入值。
func (r *Report) addf(code, format string, params map[string]interface{}, args ...interface{}) {
	text := fmt.Sprintf(format, args...)
	r.Errors = append(r.Errors, text)
	r.ErrorMessages = append(r.ErrorMessages, models.Msg(code, text, params))
}

func (r *Report) addwf(code, format string, params map[string]interface{}, args ...interface{}) {
	text := fmt.Sprintf(format, args...)
	r.Warnings = append(r.Warnings, text)
	r.WarningMessages = append(r.WarningMessages, models.Msg(code, text, params))
}

// AddError / AddWarning 供调用方（编排器）注入上下文相关的结论，
// 如重名取舍在严格开关下的升降级。签名保持不变（兼容扩展）；伴生
// 数组登记无 code 的纯回退条目，旧消费端不受影响。
func (r *Report) AddError(msg string) {
	r.Errors = append(r.Errors, msg)
	r.ErrorMessages = append(r.ErrorMessages, models.Plain(msg))
}
func (r *Report) AddWarning(msg string) {
	r.Warnings = append(r.Warnings, msg)
	r.WarningMessages = append(r.WarningMessages, models.Plain(msg))
}

// ValidateAggregate 对装载结果做全量校验：单清单字段规则 +
// 跨清单一致性（依赖存在性、依赖环、端口冲突）。
// 入参应已去重（LoadAggregate 按确定性规则取舍重名并返回
// DuplicateGroup；重名的升降级由调用方按开关处理，不在这里硬阻断）。
// 装载错误以 loadErrors 传入，一并体现在报告中。
func ValidateAggregate(manifests []*Manifest, loadErrors []error) *Report {
	rep := &Report{Manifests: manifests, Warnings: []string{}}
	for _, err := range loadErrors {
		rep.addf("validate_load_error", "load: %v", ps("error", err.Error()), err)
	}

	byProject := make(map[string]*Manifest)
	for _, m := range manifests {
		validateSingle(rep, m)
		if m.Project == "" {
			continue
		}
		byProject[m.Project] = m
	}

	validatePortsCrossProject(rep, manifests)
	validateDependencies(rep, byProject)
	return rep
}

// ValidateServiceFile checks a single manifest before its dependencies are resolved.
func ValidateServiceFile(m *Manifest) *Report {
	rep := &Report{}
	validateSingle(rep, m)
	return rep
}

func IsValidProjectName(name string) bool { return projectNameRe.MatchString(name) }

func validateSingle(rep *Report, m *Manifest) {
	ctx := m.Project
	if ctx == "" {
		ctx = m.SourcePath
	}

	if m.ManifestVersion != SchemaVersion {
		rep.addf("validate_manifest_version_mismatch", "%s: manifest_version 必须为 %d（当前 %d）",
			ps("at", ctx, "required", SchemaVersion, "current", m.ManifestVersion), ctx, SchemaVersion, m.ManifestVersion)
	}
	switch m.Kind {
	case "service", "external", "plugin", "static_site":
	default:
		rep.addf("validate_kind_invalid", "%s: kind 必须为 service、external、plugin 或 static_site（当前 %q）",
			ps("at", ctx, "current", m.Kind), ctx, m.Kind)
	}
	if m.Project == "" {
		rep.addf("validate_project_empty", "%s: project 不能为空", ps("path", m.SourcePath), m.SourcePath)
	} else if !IsValidProjectName(m.Project) {
		rep.addf("validate_project_name_invalid", "%s: project 只能包含小写字母、数字与连字符且以字母数字开头", ps("at", ctx), ctx)
	}
	switch m.Runtime {
	case "", "baremetal", "container":
	default:
		rep.addf("validate_runtime_invalid", "%s: runtime 必须为 baremetal 或 container（当前 %q）",
			ps("at", ctx, "current", m.Runtime), ctx, m.Runtime)
	}
	if m.Container.Enabled {
		rep.addf("validate_container_enabled_retired", "%s: container.enabled 已退役（2026-11-08 全仓扫描确认无清单在用），请改用顶层 runtime 选择器",
			ps("at", ctx), ctx)
	}
	if m.Discovery.Depth < 0 || m.Discovery.Depth > 8 {
		rep.addf("validate_discovery_depth_range", "%s: discovery.depth 必须在 0-8 之间（当前 %d）",
			ps("at", ctx, "current", m.Discovery.Depth), ctx, m.Discovery.Depth)
	}
	art := m.Baremetal.Artifact
	for version, path := range art.LocalVersions {
		if m.Kind != "service" || art.Source != "local_path" ||
			!localVersionRe.MatchString(version) || version == m.ServiceVersion || strings.TrimSpace(path) == "" {
			rep.addf("validate_local_version_entry", "%s: baremetal.artifact.local_versions[%q] requires a service with source=local_path, a distinct version, and a path",
				ps("at", ctx, "version", version), ctx, version)
		}
	}
	validateFileUpdateHooks(rep, m)
	// digest 是生效引用（不是信息性声明）：无论 runtime 选择哪一段，
	// 声明了就必须形态合法，否则宁可拒绝装载。
	if m.Container.Image.Digest != "" && !imageDigestRe.MatchString(m.Container.Image.Digest) {
		rep.addf("validate_image_digest_format", "%s: container.image.digest 必须为 sha256:<64 位十六进制>（当前 %q）",
			ps("at", ctx, "current", m.Container.Image.Digest), ctx, m.Container.Image.Digest)
	}

	if m.IsExternal() {
		validateExternal(rep, m)
		return
	}
	if m.IsStaticSite() {
		validateStaticSiteFacts(rep, m)
		return
	}
	validateStaticSiteFacts(rep, m)

	if m.DisplayName == "" {
		rep.addf("validate_display_name_empty", "%s: display_name 不能为空", ps("at", ctx), ctx)
	}
	if !validGroups[m.Group] {
		rep.addf("validate_group_invalid", "%s: group 非法（当前 %q）", ps("at", ctx, "current", m.Group), ctx, m.Group)
	}
	if m.ServiceVersion == "" {
		rep.addf("validate_service_version_empty", "%s: service_version 不能为空", ps("at", ctx), ctx)
	}

	if !m.IsPlugin() && m.Plugin != nil {
		rep.addf("validate_plugin_section_kind", "%s: 仅 kind=plugin 清单可声明 plugin 段", ps("at", ctx), ctx)
	}

	validateFacts(rep, m)
	if m.IsPlugin() {
		validatePlugin(rep, m)
		return
	}
	// 两段共存、按选择器校验生效的一段；未生效段为信息性声明不校验。
	if m.Runtime == "container" {
		validateContainer(rep, m)
	} else {
		validateBaremetal(rep, m)
	}
}

func validateFileUpdateHooks(rep *Report, m *Manifest) {
	hooks := m.Hooks.AfterFileUpdate
	if len(hooks) == 0 {
		return
	}
	ctx := m.Project
	if ctx == "" {
		ctx = m.SourcePath
	}
	// 编排器实际重启的项目才可挂文件更新钩子：tinyvisor，或声明了 panel 接线
	// 的 aapanel（panel 声明在此按存在性判断，manager 可能被部署上下文覆盖）。
	if m.Kind != "service" || m.Runtime == "container" ||
		(m.Baremetal.Process.Manager != "tinyvisor" && m.Baremetal.Process.Panel == nil) {
		rep.addf("validate_after_file_update_scope", "%s: hooks.after_file_update 仅支持 baremetal 且由编排器重启（manager=tinyvisor 或声明 baremetal.process.panel）的 service 清单",
			ps("at", ctx), ctx)
	}
	if len(hooks) > 16 {
		rep.addf("validate_after_file_update_count", "%s: hooks.after_file_update 最多 16 个动作（当前 %d）",
			ps("at", ctx, "current", len(hooks)), ctx, len(hooks))
	}
	for i, action := range hooks {
		at := fmt.Sprintf("%s: hooks.after_file_update[%d]", ctx, i)
		if action.Name != "" && strings.TrimSpace(action.Name) == "" {
			rep.addf("validate_name_blank", "%s: name 不能为空白", ps("at", at), at)
		}
		if action.TimeoutSeconds < 0 || action.TimeoutSeconds > 300 {
			rep.addf("validate_hook_timeout_range", "%s: timeout_seconds 必须在 0-300 之间（当前 %d）",
				ps("at", at, "current", action.TimeoutSeconds), at, action.TimeoutSeconds)
		}
		switch action.Type {
		case "shell":
			if _, err := m.ResolveHookScript(action.Script); err != nil {
				rep.addf("validate_hook_script_resolve", "%s: %v", ps("at", at, "error", err.Error()), at, err)
			}
			if strings.Contains(action.Script, "${") {
				rep.addf("validate_hook_script_placeholder", "%s: script 路径不允许占位符", ps("at", at), at)
			}
			if len(action.Args) > 32 {
				rep.addf("validate_hook_args_count", "%s: args 最多 32 个", ps("at", at), at)
			}
			for _, arg := range action.Args {
				if strings.Contains(arg, "${") {
					rep.addf("validate_hook_args_secret", "%s: args 不允许密钥引用；请改用 env 注入，避免密钥进入进程参数", ps("at", at), at)
				}
			}
			if len(action.Env) > 32 {
				rep.addf("validate_hook_env_count", "%s: env 最多 32 项", ps("at", at), at)
			}
			for key, value := range action.Env {
				if !hookEnvNameRe.MatchString(key) {
					rep.addf("validate_hook_env_name_invalid", "%s: env 名称 %q 不是合法环境变量名", ps("at", at, "name", key), at, key)
				}
				switch key {
				case "HA_PROJECT", "HA_SERVICE_VERSION", "HA_DEPLOY_VERSION", "HA_RELEASE_DIR", "HA_ARTIFACT_PATH", "HA_ARTIFACT_SHA256":
					rep.addf("validate_hook_env_reserved", "%s: env 名称 %q 由编排器保留", ps("at", at, "name", key), at, key)
				}
				if strings.Contains(value, "${") && !smokeSecretRefRe.MatchString(value) {
					rep.addf("validate_hook_env_secret_ref", "%s: env[%s] 含 ${...} 但不是完整的 ${secret:<name>} 引用",
						ps("at", at, "name", key), at, key)
				}
			}
			if action.URL != "" || action.Method != "" || action.Headers != nil || action.Body != "" || action.ContentType != "" || action.ExpectStatus != 0 {
				rep.addf("validate_hook_shell_http_fields", "%s: shell 动作不允许声明 HTTP 专用字段", ps("at", at), at)
			}
		case "http":
			if action.Script != "" || action.Args != nil || action.Env != nil {
				rep.addf("validate_hook_http_shell_fields", "%s: http 动作不允许声明 shell 专用字段", ps("at", at), at)
			}
			parsed, err := url.Parse(action.URL)
			if err != nil || parsed.Hostname() == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
				rep.addf("validate_hook_url_invalid", "%s: url 必须是带主机名的 http/https 绝对地址", ps("at", at), at)
			} else {
				if parsed.User != nil || parsed.Fragment != "" {
					rep.addf("validate_hook_url_userinfo_fragment", "%s: url 不允许用户信息或 fragment", ps("at", at), at)
				}
			}
			if strings.Contains(action.URL, "${") {
				rep.addf("validate_hook_url_secret", "%s: url 不允许密钥引用；请使用 headers", ps("at", at), at)
			}
			method := strings.ToUpper(action.Method)
			if method == "" {
				method = "GET"
			}
			if !validHookMethods[method] {
				rep.addf("validate_hook_method_invalid", "%s: method 非法（%q）", ps("at", at, "current", action.Method), at, action.Method)
			}
			if len(action.Headers) > 32 {
				rep.addf("validate_hook_headers_count", "%s: headers 最多 32 项", ps("at", at), at)
			}
			for key, value := range action.Headers {
				if !hookHeaderNameRe.MatchString(key) || strings.ContainsAny(value, "\r\n") {
					rep.addf("validate_hook_header_invalid", "%s: headers[%q] 名称或值非法", ps("at", at, "name", key), at, key)
				}
				if strings.Contains(value, "${") && !smokeSecretRefRe.MatchString(value) {
					rep.addf("validate_headers_secret_ref", "%s: headers[%s] 含 ${...} 但不是完整的 ${secret:<name>} 引用",
						ps("at", at, "name", key), at, key)
				}
			}
			if strings.ContainsAny(action.ContentType, "\r\n") {
				rep.addf("validate_hook_content_type_newline", "%s: content_type 不允许换行", ps("at", at), at)
			}
			for _, token := range smokeBraceTokenRe.FindAllString(action.Body, -1) {
				if !smokeSecretAnyRe.MatchString(token) {
					rep.addf("validate_body_placeholder", "%s: body 含非法占位符 %q（只允许 ${secret:<name>}）",
						ps("at", at, "token", token), at, token)
				}
			}
			if action.ExpectStatus != 0 && (action.ExpectStatus < 100 || action.ExpectStatus > 599) {
				rep.addf("validate_expect_status_out_of_range", "%s: expect_status 越界（%d）", ps("at", at, "current", action.ExpectStatus), at, action.ExpectStatus)
			}
		default:
			rep.addf("validate_hook_type_invalid", "%s: type 必须为 shell 或 http（当前 %q）", ps("at", at, "current", action.Type), at, action.Type)
		}
	}
}

func validateFacts(rep *Report, m *Manifest) {
	ctx := m.Project

	portNames := make(map[string]bool)
	for _, p := range m.Facts.Ports {
		if p.Name == "" {
			rep.addf("validate_port_name_missing", "%s: facts.ports 存在无名端口", ps("project", ctx), ctx)
			continue
		}
		if portNames[p.Name] {
			rep.addf("validate_port_name_duplicate", "%s: facts.ports 端口名 %q 重复", ps("project", ctx, "name", p.Name), ctx, p.Name)
		}
		portNames[p.Name] = true
		if p.Port < 1 || p.Port > 65535 {
			rep.addf("validate_port_out_of_range", "%s: facts.ports[%s] 端口越界（%d）",
				ps("project", ctx, "name", p.Name, "port", p.Port), ctx, p.Name, p.Port)
		}
		switch p.Exposure {
		case "", "public", "loopback":
		default:
			rep.addf("validate_port_exposure_invalid", "%s: facts.ports[%s] exposure 非法（%q）",
				ps("project", ctx, "name", p.Name, "current", p.Exposure), ctx, p.Name, p.Exposure)
		}
	}

	probe := m.Facts.Health.HTTP
	if probe == nil {
		// 插件型产物没有自己的进程与健康面：豁免。
		if !m.IsPlugin() {
			rep.addf("validate_health_http_required", "%s: facts.health.http 必填（编排器健康判定与状态可见性依赖它）", ps("project", ctx), ctx)
		}
	} else {
		if !portNames[probe.PortName] {
			rep.addf("validate_health_port_undeclared", "%s: facts.health.http.port_name %q 未在 facts.ports 中声明",
				ps("project", ctx, "name", probe.PortName), ctx, probe.PortName)
		}
		if !strings.HasPrefix(probe.Path, "/") {
			rep.addf("validate_health_path_slash", "%s: facts.health.http.path 必须以 / 开头", ps("project", ctx), ctx)
		}
		if probe.ExpectStatus == 0 {
			probe.ExpectStatus = 200
		}
		if probe.TimeoutSeconds <= 0 {
			probe.TimeoutSeconds = 5
		}
		if probe.IntervalSeconds <= 0 {
			probe.IntervalSeconds = 2
		}
		if probe.Retries <= 0 {
			probe.Retries = 30
		}
	}

	for _, d := range m.Facts.DependsOn {
		if d.Project == "" {
			rep.addf("validate_dependency_empty", "%s: facts.depends_on 存在空依赖", ps("project", ctx), ctx)
			continue
		}
		if d.Project == m.Project {
			rep.addf("validate_dependency_self", "%s: 不能依赖自身", ps("project", ctx), ctx)
		}
		switch d.Kind {
		case "", "required", "optional":
		default:
			rep.addf("validate_dependency_kind_invalid", "%s: facts.depends_on[%s] kind 非法（%q）",
				ps("project", ctx, "dependency", d.Project, "current", d.Kind), ctx, d.Project, d.Kind)
		}
	}

	switch m.Facts.Migration.Mode {
	case "", "auto_on_startup", "manual", "none":
	default:
		rep.addf("validate_migration_mode_invalid", "%s: facts.migration.mode 非法（%q）",
			ps("project", ctx, "current", m.Facts.Migration.Mode), ctx, m.Facts.Migration.Mode)
	}

	validateSmoke(rep, m, portNames)
}

// validateSmoke 校验 facts.smoke 段：请求要素合法、密钥只以
// ${secret:<name>} 形态出现（值从凭据文件解析，绝不写进 Manifest）。
func validateSmoke(rep *Report, m *Manifest, portNames map[string]bool) {
	for i, s := range m.Facts.Smoke {
		ctx := fmt.Sprintf("%s: facts.smoke[%d]", m.Project, i)
		if s.Name != "" && strings.TrimSpace(s.Name) == "" {
			rep.addf("validate_name_blank", "%s: name 不能为空白", ps("at", ctx), ctx)
		}
		method := strings.ToUpper(s.Method)
		if method == "" {
			method = "GET"
		}
		if !validSmokeMethods[method] {
			rep.addf("validate_smoke_method_invalid", "%s: method 非法（%q），支持 GET|POST|PUT|DELETE", ps("at", ctx, "current", s.Method), ctx, s.Method)
		}
		if !strings.HasPrefix(s.Path, "/") {
			rep.addf("validate_smoke_path_slash", "%s: path 必须以 / 开头", ps("at", ctx), ctx)
		}
		if s.PortName != "" && !portNames[s.PortName] {
			rep.addf("validate_smoke_port_undeclared", "%s: port_name %q 未在 facts.ports 中声明", ps("at", ctx, "name", s.PortName), ctx, s.PortName)
		}
		if s.ExpectStatus == 0 {
			s.ExpectStatus = 200
		}
		if s.ExpectStatus < 100 || s.ExpectStatus > 599 {
			rep.addf("validate_expect_status_out_of_range", "%s: expect_status 越界（%d）", ps("at", ctx, "current", s.ExpectStatus), ctx, s.ExpectStatus)
		}
		if s.TimeoutSeconds < 0 {
			rep.addf("validate_smoke_timeout_negative", "%s: timeout_seconds 不能为负", ps("at", ctx), ctx)
		}
		for k, v := range s.Headers {
			// 头值：要么纯字面量，要么整值密钥引用（不允许半截嵌入，
			// 避免误把密钥片段当普通值提交进仓库）。
			if strings.Contains(v, "${") && !smokeSecretRefRe.MatchString(v) {
				rep.addf("validate_headers_secret_ref", "%s: headers[%s] 含 ${...} 但不是完整的 ${secret:<name>} 引用", ps("at", ctx, "name", k), ctx, k)
			}
		}
		// 请求体：任何 ${...} 都必须是合法密钥引用。
		for _, tok := range smokeBraceTokenRe.FindAllString(s.Body, -1) {
			if !smokeSecretAnyRe.MatchString(tok) {
				rep.addf("validate_body_placeholder", "%s: body 含非法占位符 %q（只允许 ${secret:<name>}）", ps("at", ctx, "token", tok), ctx, tok)
			}
		}
	}
}

// validateContainer 校验 runtime=container 时的执行段。
// 密钥边界：清单任何位置都不允许出现疑似凭据值——装载层
// (LoadFile scanCredentials) 已做代码级拦截，这里不重复。
func validateContainer(rep *Report, m *Manifest) {
	ctx := m.Project
	c := m.Container

	// install.root 对容器项目同样必填：它是卷宿主侧的根目录。
	if m.Baremetal.Install.Root == "" || !strings.HasPrefix(m.Baremetal.Install.Root, "/") {
		rep.addf("validate_container_install_root", "%s: 容器项目同样要求 baremetal.install.root 为绝对路径（卷的宿主侧根）", ps("project", ctx), ctx)
	}

	if !validImageSources[c.Image.Source] {
		rep.addf("validate_image_source_invalid", "%s: container.image.source 非法（当前 %q），支持 build | local_image | registry",
			ps("project", ctx, "current", c.Image.Source), ctx, c.Image.Source)
	}
	switch c.Image.Source {
	case "build":
		if c.Image.Context == "" {
			rep.addf("validate_image_context_required", "%s: container.image.context 必填（build 来源）", ps("project", ctx), ctx)
		} else if filepath.IsAbs(c.Image.Context) || strings.HasPrefix(filepath.Clean(c.Image.Context), "..") {
			rep.addf("validate_image_context_relative", "%s: container.image.context 必须为仓库根内的相对路径", ps("project", ctx), ctx)
		}
	case "local_image":
		if c.Image.LocalPath == "" {
			rep.addf("validate_image_local_path_required", "%s: container.image.local_path 必填（local_image 来源）", ps("project", ctx), ctx)
		}
	case "registry":
		if c.Image.Repo == "" {
			rep.addf("validate_image_repo_required", "%s: container.image.repo 必填（registry 来源）", ps("project", ctx), ctx)
		}
		if c.Image.Tag == "" && c.Image.Digest == "" {
			rep.addf("validate_image_tag_or_digest", "%s: container.image.tag 与 digest 至少声明一个（registry 来源）", ps("project", ctx), ctx)
		}
		if c.Image.Digest != "" && !imageDigestRe.MatchString(c.Image.Digest) {
			rep.addf("validate_image_digest_format", "%s: container.image.digest 必须为 sha256:<64 位十六进制>（当前 %q）",
				ps("project", ctx, "current", c.Image.Digest), ctx, c.Image.Digest)
		}
	}

	portNames := make(map[string]bool)
	for _, p := range m.Facts.Ports {
		portNames[p.Name] = true
	}
	for i, v := range c.Volumes {
		if !strings.HasPrefix(v.Container, "/") {
			rep.addf("validate_volume_container_abs", "%s: container.volumes[%d].container 必须为容器内绝对路径", ps("project", ctx, "index", i), ctx, i)
		}
		if v.HostRelative == "" {
			rep.addf("validate_volume_host_relative_required", "%s: container.volumes[%d].host_relative 必填", ps("project", ctx, "index", i), ctx, i)
			continue
		}
		if cleaned := filepath.Clean(v.HostRelative); filepath.IsAbs(v.HostRelative) || cleaned != v.HostRelative || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			rep.addf("validate_volume_host_relative_escape", "%s: container.volumes[%d].host_relative 必须为相对容器根的路径（不允许 ..）",
				ps("project", ctx, "index", i), ctx, i)
		}
	}
	for name := range c.ContainerPorts {
		if !portNames[name] {
			rep.addf("validate_container_port_undeclared", "%s: container.container_ports 端口名 %q 未在 facts.ports 中声明",
				ps("project", ctx, "name", name), ctx, name)
		}
	}
}

func validateExternal(rep *Report, m *Manifest) {
	ctx := m.Project
	if len(m.Facts.Ports) == 0 {
		rep.addf("validate_external_ports_required", "%s: external 清单必须声明 facts.ports（可达性检查目标）", ps("project", ctx), ctx)
	}
	if m.Facts.External == nil || m.Facts.External.Host == "" {
		rep.addf("validate_external_host_required", "%s: external 清单必须声明 facts.external.host", ps("project", ctx), ctx)
	}
}

// validateStaticSiteFacts 校验 facts.static_site 声明（形状与 Grail 侧
// producerSiteFacts 对齐）。producer 站点由 producer 服务清单声明
//（content_source 必须 producer，且必须有 static_assets 输出目录）；
// kind=static_site 条目必须带 static_site 事实。裸 static_assets 不产生
// 站点，这里不强制——只有显式声明 static_site 才进入站点编排。
func validateStaticSiteFacts(rep *Report, m *Manifest) {
	ctx := m.Project
	if ctx == "" {
		ctx = m.SourcePath
	}
	ss := m.Facts.StaticSite
	if ss == nil {
		if m.IsStaticSite() {
			rep.addf("validate_static_site_facts_required", "%s: static_site 清单必须声明 facts.static_site", ps("at", ctx), ctx)
		}
		return
	}
	switch {
	case m.IsStaticSite():
		if ss.ContentSource != "grail" && ss.ContentSource != "producer" {
			rep.addf("validate_static_site_content_source", "%s: facts.static_site.content_source 必须为 grail 或 producer（当前 %q）",
				ps("at", ctx, "current", ss.ContentSource), ctx, ss.ContentSource)
		}
	case m.Kind == "service":
		if ss.ContentSource != "producer" {
			rep.addf("validate_static_site_content_source", "%s: 服务清单的 facts.static_site.content_source 必须为 producer（当前 %q）",
				ps("at", ctx, "current", ss.ContentSource), ctx, ss.ContentSource)
		}
	default:
		rep.addf("validate_static_site_kind", "%s: facts.static_site 只对 service 或 static_site 清单有效（kind %q）",
			ps("at", ctx, "kind", m.Kind), ctx, m.Kind)
	}
	if strings.TrimSpace(ss.ServiceID) == "" {
		rep.addf("validate_static_site_service_id", "%s: facts.static_site.service_id 不能为空", ps("at", ctx), ctx)
	}
	switch ss.Routing {
	case "", "static", "spa":
	default:
		rep.addf("validate_static_site_routing", "%s: facts.static_site.routing 必须为 static 或 spa（当前 %q）",
			ps("at", ctx, "current", ss.Routing), ctx, ss.Routing)
	}
	if len(ss.Probes) == 0 {
		rep.addf("validate_static_site_probes_required", "%s: facts.static_site.probes 至少要有一条探针", ps("at", ctx), ctx)
	}
	for i, probe := range ss.Probes {
		if !strings.HasPrefix(probe.Path, "/") {
			rep.addf("validate_static_site_probe_path", "%s: facts.static_site.probes[%d].path 必须以 / 开头（当前 %q）",
				ps("at", ctx, "index", i, "path", probe.Path), ctx, i, probe.Path)
		}
		if probe.Status < 100 || probe.Status > 599 {
			rep.addf("validate_static_site_probe_status", "%s: facts.static_site.probes[%d].status 必须在 100-599（当前 %d）",
				ps("at", ctx, "index", i, "status", probe.Status), ctx, i, probe.Status)
		}
	}
	if m.Kind == "service" {
		assets := strings.TrimSpace(m.Facts.StaticAssets)
		if assets == "" {
			rep.addf("validate_static_site_assets_required", "%s: 声明 facts.static_site 的服务必须同时声明 facts.static_assets（站点根=install_root+输出目录）",
				ps("at", ctx), ctx)
		} else if filepath.IsAbs(assets) {
			rep.addf("validate_static_site_assets_absolute", "%s: facts.static_assets 必须相对 producer install_root（当前 %q）",
				ps("at", ctx, "assets", assets), ctx, assets)
		}
	}
}

// validatePlugin 校验 kind=plugin 清单的安装目标与产物声明。
// 缺字段一律响亮失败：插件条目宁可拒绝装载，也不允许含糊登记。
func validatePlugin(rep *Report, m *Manifest) {
	ctx := m.Project
	p := m.Plugin
	if p == nil {
		rep.addf("validate_plugin_section_required", "%s: kind=plugin 清单必须声明 plugin 段（runtime/plugins_dir/artifact）", ps("project", ctx), ctx)
		return
	}

	// 插件没有自己的进程：裸金属/容器执行段对它无意义，出现即报错。
	if m.Baremetal.Process.Manager != "" {
		rep.addf("validate_plugin_manager_forbidden", "%s: kind=plugin 清单不应携带 baremetal.process.manager（插件没有自己的进程）", ps("project", ctx), ctx)
	}
	if m.Runtime == "container" {
		rep.addf("validate_plugin_runtime_container", "%s: kind=plugin 清单的 runtime 不能为 container（插件装进目标运行时，不是容器）", ps("project", ctx), ctx)
	}

	if strings.TrimSpace(p.Runtime) == "" {
		rep.addf("validate_plugin_runtime_required", "%s: plugin.runtime 必填（承载插件的目标运行时，如 velocity-proxy / bukkit-server）", ps("project", ctx), ctx)
	}
	if p.TargetProject == m.Project {
		rep.addf("validate_plugin_target_self", "%s: plugin.target_project 不能指向自身", ps("project", ctx), ctx)
	}

	dir := p.PluginsDir
	if strings.TrimSpace(dir) == "" {
		rep.addf("validate_plugin_dir_required", "%s: plugin.plugins_dir 必填（插件产物放入的目录，相对目标运行时工作目录，如 plugins）", ps("project", ctx), ctx)
	} else if filepath.IsAbs(dir) {
		rep.addf("validate_plugin_dir_relative", "%s: plugin.plugins_dir 必须为相对目标运行时工作目录的路径", ps("project", ctx), ctx)
	} else if cleaned := filepath.Clean(dir); cleaned != dir || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		rep.addf("validate_plugin_dir_escape", "%s: plugin.plugins_dir 非法（不允许 .. 或非规范路径）", ps("project", ctx), ctx)
	}

	art := p.Artifact
	if !validSources[art.Source] {
		rep.addf("validate_plugin_artifact_source_invalid", "%s: plugin.artifact.source 非法（当前 %q），支持 ci_release | local_path | grail",
			ps("project", ctx, "current", art.Source), ctx, art.Source)
		return
	}
	switch art.Source {
	case "ci_release":
		if art.Release.Repo == "" {
			rep.addf("validate_plugin_release_repo_required", "%s: plugin.artifact.release.repo 必填", ps("project", ctx), ctx)
		}
	case "local_path":
		if art.LocalPath == "" {
			rep.addf("validate_plugin_local_path_required", "%s: plugin.artifact.local_path 必填", ps("project", ctx), ctx)
		}
	case "grail":
		validateGrailSpec(rep, ctx, "plugin.artifact.grail", art.Grail)
	}
}

var localVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func validateBaremetal(rep *Report, m *Manifest) {
	ctx := m.Project
	bm := m.Baremetal

	// 只声明 baremetal.artifacts[]（契约 1.19.0）时，把首个条目具化成主单元
	// 声明——与 inst.KeepReleases 同一类装载期归一化：取包、守卫与各视图里的
	// artifact_source 继续读单数 artifact，不必每处再判数组。
	if bm.Artifact.Source == "" && len(bm.Artifacts) > 0 {
		m.Baremetal.Artifact = bm.Artifacts[0]
		bm.Artifact = m.Baremetal.Artifact
	}

	switch bm.Process.Manager {
	case "":
		rep.addf("validate_manager_required", "%s: baremetal.process.manager 必填", ps("project", ctx), ctx)
		return
	case "aapanel", "manual":
		// foreign：编排器只读，执行段可选；若声明了仍做基本检查。
		if bm.Process.Manager == "manual" {
			return
		}
	case "tinyvisor":
	default:
		rep.addf("validate_manager_invalid", "%s: baremetal.process.manager 非法（%q）", ps("project", ctx, "current", bm.Process.Manager), ctx, bm.Process.Manager)
		return
	}

	tv := bm.Process.Tinyvisor
	switch tv.RestartPolicy {
	case "", "never", "always", "unless-stopped", "on-failure":
	default:
		rep.addf("validate_restart_policy_invalid", "%s: baremetal.process.tinyvisor.restart_policy 非法（%q）",
			ps("project", ctx, "current", tv.RestartPolicy), ctx, tv.RestartPolicy)
	}

	if p := bm.Process.Panel; p != nil {
		if bm.Process.Manager != "aapanel" {
			rep.addwf("validate_panel_ignored", "%s: baremetal.process.panel 仅在 manager=aapanel 时生效（当前 %q），按冗余声明忽略",
				ps("project", ctx, "current", bm.Process.Manager), ctx, bm.Process.Manager)
		}
		switch p.StartMode {
		case "", "panel", "native":
		default:
			rep.addf("validate_panel_start_mode_invalid", "%s: baremetal.process.panel.start_mode 非法（%q），支持 panel | native",
				ps("project", ctx, "current", p.StartMode), ctx, p.StartMode)
		}
		if strings.ContainsAny(p.ProjectName, "/\\\x00") {
			rep.addf("validate_panel_project_name_path", "%s: baremetal.process.panel.project_name 不能包含路径分隔符", ps("project", ctx), ctx)
		}
	}

	inst := bm.Install
	// 守卫纳管（aapanel + panel 声明）与 tinyvisor 同为编排器实际执行的项目：
	// 需要具体的 <root>/current/<bin> 作为 expected_exe，执行段不许留 unknown。
	strict := bm.Process.Manager == "tinyvisor" ||
		(bm.Process.Manager == "aapanel" && bm.Process.Panel != nil)
	if strict {
		// 编排器实际执行的项目：严格要求。留 unknown 会让守卫拿到一个
		// 不存在的 expected_exe（<root>/current/<bin>），强校验形同虚设，
		// 所以这里把 unknown 视为未填。
		if inst.Root == "" || inst.Root == "unknown" {
			rep.addf("validate_install_root_required", "%s: baremetal.install.root 必填，纳管项目不能留 unknown（编排器要靠它拼 <root>/current/<bin>）", ps("project", ctx), ctx)
		} else if !strings.HasPrefix(inst.Root, "/") {
			rep.addf("validate_install_root_abs", "%s: baremetal.install.root 必须为绝对路径", ps("project", ctx), ctx)
		}
		if inst.BinaryName == "" || inst.BinaryName == "unknown" {
			rep.addf("validate_binary_name_required", "%s: baremetal.install.binary_name 必填，纳管项目不能留 unknown（release 目录内的可执行文件名）", ps("project", ctx), ctx)
		} else if !binaryNameRe.MatchString(inst.BinaryName) || strings.Contains(inst.BinaryName, "..") {
			rep.addf("validate_binary_name_invalid", "%s: baremetal.install.binary_name 非法", ps("project", ctx), ctx)
		}
	} else {
		// foreign（aapanel/manual）：执行段为信息性声明，允许以 "unknown"
		// 如实记录未定项（现状文档化策略）；仅在有值且明显非法时报错。
		if inst.Root != "" && inst.Root != "unknown" && !strings.HasPrefix(inst.Root, "/") {
			rep.addf("validate_install_root_abs_or_unknown", "%s: baremetal.install.root 必须为绝对路径或 unknown", ps("project", ctx), ctx)
		}
		if inst.BinaryName != "" && inst.BinaryName != "unknown" &&
			(!binaryNameRe.MatchString(inst.BinaryName) || strings.Contains(inst.BinaryName, "..")) {
			rep.addf("validate_binary_name_invalid", "%s: baremetal.install.binary_name 非法", ps("project", ctx), ctx)
		}
	}
	if inst.Layout != "" && inst.Layout != "releases" {
		rep.addf("validate_layout_unsupported", "%s: baremetal.install.layout 当前仅支持 releases", ps("project", ctx), ctx)
	}
	// Accept the legacy key while exposing the fixed two-release policy.
	inst.KeepReleases = 2
	if inst.SharedData != "" {
		// 必须相对部署根、不含 ..（防止逃出部署根或被版本清理波及）。
		if filepath.IsAbs(inst.SharedData) {
			rep.addf("validate_shared_data_relative", "%s: baremetal.install.shared_data 必须为相对部署根的路径", ps("project", ctx), ctx)
		} else if cleaned := filepath.Clean(inst.SharedData); cleaned != inst.SharedData || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			rep.addf("validate_shared_data_escape", "%s: baremetal.install.shared_data 非法（不允许 .. 或非规范路径）", ps("project", ctx), ctx)
		}
	}

	art := bm.Artifact
	if bm.Process.Manager != "tinyvisor" && !strict {
		// 只读 foreign（manual / 未纳管 aapanel）：产物段为信息性声明。
		return
	}
	if len(bm.Artifacts) > 0 {
		// 数组声明即在册产物全集，逐条按同一套来源规则校验。
		validateBaremetalArtifacts(rep, ctx, bm)
		return
	}
	if !validSources[art.Source] {
		rep.addf("validate_artifact_source_invalid", "%s: baremetal.artifact.source 非法（%q），支持 ci_release | local_path | grail",
			ps("project", ctx, "current", art.Source), ctx, art.Source)
		return
	}
	switch art.Source {
	case "ci_release":
		if art.Release.Repo == "" {
			rep.addf("validate_release_repo_required", "%s: baremetal.artifact.release.repo 必填", ps("project", ctx), ctx)
		}
	case "local_path":
		if art.LocalPath == "" {
			rep.addf("validate_local_path_required", "%s: baremetal.artifact.local_path 必填", ps("project", ctx), ctx)
		}
	case "grail":
		validateGrailSpec(rep, ctx, "baremetal.artifact.grail", art.Grail)
	}
}

// validateBaremetalArtifacts 校验 baremetal.artifacts[]（契约 1.19.0）：数组是
// 该服务在册产物的全集，逐条套用与单数 artifact 相同的来源规则，定位前缀换成数组
// 下标。主单元的可执行文件名仍取 baremetal.install.binary_name；附属单元按声明
// 推导落盘文件名（见 ArtifactSpec.StageName），unit 非法或与主单元/彼此撞名一律
// 拒绝——否则多单元字节会在同一个 release 目录里互相覆盖。
func validateBaremetalArtifacts(rep *Report, ctx string, bm Baremetal) {
	names := make(map[string]int, len(bm.Artifacts))
	for i, art := range bm.Artifacts {
		prefix := fmt.Sprintf("baremetal.artifacts[%d]", i)
		if !validSources[art.Source] {
			rep.addf("validate_artifact_source_invalid", "%s: %s.source 非法（%q），支持 ci_release | local_path | grail",
				ps("project", ctx, "field", prefix+".source", "current", art.Source), ctx, prefix, art.Source)
			continue
		}
		switch art.Source {
		case "ci_release":
			if art.Release.Repo == "" {
				rep.addf("validate_release_repo_required", "%s: %s.release.repo 必填", ps("project", ctx, "field", prefix+".release.repo"), ctx, prefix)
			}
		case "local_path":
			if art.LocalPath == "" {
				rep.addf("validate_local_path_required", "%s: %s.local_path 必填", ps("project", ctx, "field", prefix+".local_path"), ctx, prefix)
			}
		case "grail":
			validateGrailSpec(rep, ctx, prefix+".grail", art.Grail)
		}
		if art.Unit != "" && (!binaryNameRe.MatchString(art.Unit) || strings.Contains(art.Unit, "..") || art.Unit == "unknown") {
			rep.addf("validate_binary_name_invalid", "%s: unit 非法（需匹配 ^[A-Za-z0-9._-]+$、不含 .. 且不得为 unknown）",
				ps("project", ctx, "field", prefix+".unit", "binary_name", art.Unit), ctx)
		}
		if i == 0 {
			continue // 主单元沿用 baremetal.install.binary_name，不参与撞名判定
		}
		name := art.StageName()
		if name == "" {
			continue
		}
		if name == bm.Install.BinaryName {
			rep.addf("validate_binary_name_invalid", "%s: %s 的落盘文件名 %s 与主可执行文件同名，会覆盖主单元字节",
				ps("project", ctx, "field", prefix+".unit", "binary_name", name), ctx, prefix, name)
			continue
		}
		if prev, dup := names[name]; dup {
			rep.addf("validate_binary_name_invalid", "%s: %s 的落盘文件名 %s 与 baremetal.artifacts[%d] 重复",
				ps("project", ctx, "field", prefix+".unit", "binary_name", name), ctx, prefix, name, prev)
			continue
		}
		names[name] = i
	}
}

// validateGrailSpec 校验 grail 来源声明：上游地址、项目、渠道合法；
// 版本与平台可选（缺省 latest / linux-amd64，见 Effective* 方法）。
// 版本号按不透明标识符对待：只要求非空时可见字符合法，不解读数字。
func validateGrailSpec(rep *Report, ctx, prefix string, g GrailSpec) {
	if g.BaseURL == "" {
		rep.addf("validate_grail_base_url_required", "%s: %s.base_url 必填", ps("project", ctx, "field", prefix+".base_url"), ctx, prefix)
	} else if !strings.HasPrefix(g.BaseURL, "http://") && !strings.HasPrefix(g.BaseURL, "https://") {
		rep.addf("validate_grail_base_url_http", "%s: %s.base_url 必须为 http(s) 地址", ps("project", ctx, "field", prefix+".base_url"), ctx, prefix)
	}
	if g.Project == "" || !projectNameRe.MatchString(g.Project) {
		rep.addf("validate_grail_project_required", "%s: %s.project 必填且须匹配 %s",
			ps("project", ctx, "field", prefix+".project", "pattern", projectNameRe.String()), ctx, prefix, projectNameRe.String())
	}
	if !validGrailChan[g.Channel] {
		rep.addf("validate_grail_channel_invalid", "%s: %s.channel 非法（%q），支持 release | candidate | ci",
			ps("project", ctx, "field", prefix+".channel", "current", g.Channel), ctx, prefix, g.Channel)
	}
	if g.Platform != "" && !grailPlatformRe.MatchString(g.Platform) {
		rep.addf("validate_grail_platform_invalid", "%s: %s.platform 非法（%q）",
			ps("project", ctx, "field", prefix+".platform", "current", g.Platform), ctx, prefix, g.Platform)
	}
}

func validatePortsCrossProject(rep *Report, manifests []*Manifest) {
	seen := make(map[int]string)
	for _, m := range manifests {
		for _, p := range m.Facts.Ports {
			if p.Port < 1 || p.Port > 65535 {
				continue
			}
			if prev, conflict := seen[p.Port]; conflict && prev != m.Project {
				rep.addf("validate_port_conflict", "port conflict: %d 同时被 %s 与 %s 声明",
					ps("port", p.Port, "previous", prev, "current", m.Project), p.Port, prev, m.Project)
				continue
			}
			seen[p.Port] = m.Project
		}
	}
}

func validateDependencies(rep *Report, byProject map[string]*Manifest) {
	for name, m := range byProject {
		for _, d := range m.Facts.DependsOn {
			if _, ok := byProject[d.Project]; !ok {
				rep.addf("validate_dependency_missing", "%s: 依赖 %q 不存在于聚合清单中", ps("project", name, "dependency", d.Project), name, d.Project)
			}
		}
		// 插件的安装目标若指向编排体系内的项目，该项目必须存在。
		if m.IsPlugin() && m.Plugin != nil && m.Plugin.TargetProject != "" {
			if _, ok := byProject[m.Plugin.TargetProject]; !ok {
				rep.addf("validate_plugin_target_missing", "%s: plugin.target_project %q 不存在于聚合清单中",
					ps("project", name, "dependency", m.Plugin.TargetProject), name, m.Plugin.TargetProject)
			}
		}
	}

	// 依赖环检测（仅沿 required/optional 全部边）。
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int)
	var cycle []string
	var dfs func(n string) bool
	dfs = func(n string) bool {
		color[n] = gray
		cycle = append(cycle, n)
		if m, ok := byProject[n]; ok {
			deps := make([]string, 0, len(m.Facts.DependsOn))
			for _, d := range m.Facts.DependsOn {
				deps = append(deps, d.Project)
			}
			sort.Strings(deps)
			for _, dep := range deps {
				if _, exists := byProject[dep]; !exists {
					continue
				}
				switch color[dep] {
				case gray:
					cycle = append(cycle, dep)
					return true
				case white:
					if dfs(dep) {
						return true
					}
				}
			}
		}
		color[n] = black
		cycle = cycle[:len(cycle)-1]
		return false
	}
	names := make([]string, 0, len(byProject))
	for name := range byProject {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if color[name] == white {
			if dfs(name) {
				rep.addf("validate_dependency_cycle", "dependency cycle: %s", ps("cycle", strings.Join(cycle, " -> ")), strings.Join(cycle, " -> "))
				break
			}
		}
	}
}

// EffectiveTag 解析 release.tag 中的 {service_version} 占位。
func (m *Manifest) EffectiveTag() string {
	tag := m.Baremetal.Artifact.Release.Tag
	if tag == "" {
		tag = "v{service_version}"
	}
	return versionTokenRe.ReplaceAllString(tag, m.ServiceVersion)
}

// EffectiveAsset 按硬约定推导资产名：<项目名>-linux-amd64。
func (m *Manifest) EffectiveAsset() string {
	if a := m.Baremetal.Artifact.Release.Asset; a != "" {
		return a
	}
	return m.Project + "-linux-amd64"
}

// EffectiveChecksumAsset 按硬约定推导校验和资产名：<项目名>-linux-amd64.sha256。
func (m *Manifest) EffectiveChecksumAsset() string {
	if a := m.Baremetal.Artifact.Release.ChecksumAsset; a != "" {
		return a
	}
	return m.EffectiveAsset() + ".sha256"
}

// EffectiveGrailVersion 返回 grail 来源的版本选择：缺省 latest；
// 支持 {service_version} 占位（与 release.tag 同约定），便于把清单
// 声明的版本与上游取件版本钉成同一个值。版本号是不透明标识符——
// 本方法除占位替换外不做任何解析或比较。
func (m *Manifest) EffectiveGrailVersion() string {
	v := m.Baremetal.Artifact.Grail.Version
	if v == "" {
		return "latest"
	}
	return versionTokenRe.ReplaceAllString(v, m.ServiceVersion)
}

// EffectiveGrailPlatform 返回 grail 来源的平台令牌：缺省 linux-amd64
// （与 ci_release 资产硬约定的目标平台一致）。
func (m *Manifest) EffectiveGrailPlatform() string {
	if p := m.Baremetal.Artifact.Grail.Platform; p != "" {
		return p
	}
	return "linux-amd64"
}
