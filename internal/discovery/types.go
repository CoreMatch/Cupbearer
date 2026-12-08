package discovery

import (
	"errors"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

const (
	MaxDirectoryEntries = 256
	MaxDiscoveryDepth   = 8
	MaxConfigBytes      = 1 << 20
	MaxConfigPorts      = 32
	MaxProbePorts       = 4
)

type Process struct {
	PID   int
	Exe   string
	Cwd   string
	Ports []int
}

type Script struct {
	Name    string
	WorkDir string
	Content string
}

type Container struct {
	Name       string
	Project    string
	WorkingDir string
}

type Snapshot struct {
	Processes  []Process
	Scripts    []Script
	Containers []Container
}

// DiscoveryReport 是一次发现的汇总。
//
// i18n 兼容扩展：Warnings/Errors/Blockers 等中文字符串字段原样保留；
// 伴生结构化数组（WarningMessages/ErrorMessages/BlockerMessages）按下标
// 与各自的字符串数组对齐，消费端按 code 查字典、缺登记回退 text。
type DiscoveryReport struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Roots       []RootReport `json:"roots"`
	Warnings    []string     `json:"warnings"`
	// WarningMessages 与 Warnings 同序的结构化文案（发现链路的
	// 环境读取失败等告警；无 code 的条目为纯 text 回退）。
	WarningMessages []models.Message `json:"warning_messages,omitempty"`
}

type RootReport struct {
	Root           string      `json:"root"`
	DiscoveryDepth int         `json:"discovery_depth"`
	Candidates     []Candidate `json:"candidates"`
	Errors         []string    `json:"errors"`
	// ErrorMessages 与 Errors 同序的结构化文案。
	ErrorMessages []models.Message `json:"error_messages,omitempty"`
	Truncated     bool             `json:"truncated"`
}

type Candidate struct {
	Directory       string   `json:"directory"`
	Project         string   `json:"project"`
	DisplayName     string   `json:"display_name"`
	DetectedManager string   `json:"detected_manager"`
	ImportManager   string   `json:"import_manager"`
	Runtime         string   `json:"runtime"`
	BinaryPath      string   `json:"binary_path,omitempty"`
	Ports           []int    `json:"ports"`
	Port            int      `json:"port,omitempty"`
	HealthPath      string   `json:"health_path,omitempty"`
	HealthStatus    int      `json:"health_status,omitempty"`
	Confidence      string   `json:"confidence"`
	Evidence        []string `json:"evidence"`
	Blockers        []string `json:"blockers"`
	// BlockerMessages 与 Blockers 同序的结构化文案（discovery_blocker_*）。
	BlockerMessages []models.Message `json:"blocker_messages,omitempty"`
	Importable      bool             `json:"importable"`
	Settings        *LiveSettings    `json:"settings,omitempty"`
	SettingsError   string           `json:"settings_error,omitempty"`
	// SettingsCode/SettingsParams 是 SettingsError 的结构化伴生
	// （discovery_settings_*；SettingsError 为空时两者缺省）。
	SettingsCode     string         `json:"settings_code,omitempty"`
	SettingsParams   map[string]any `json:"settings_params,omitempty"`
	ExistingManifest bool           `json:"existing_manifest"`
	Imported         bool           `json:"imported"`
}

type ImportItem struct {
	Directory    string `json:"directory"`
	Project      string `json:"project"`
	DisplayName  string `json:"display_name"`
	Manager      string `json:"manager"`
	Port         int    `json:"port"`
	HealthPath   string `json:"health_path"`
	HealthStatus int    `json:"health_status"`
}

type ImportRequest struct {
	Root                string       `json:"root"`
	Items               []ImportItem `json:"items"`
	SettingsRevision    string       `json:"settings_revision,omitempty"`
	ConfiguredDirectory string       `json:"configured_directory,omitempty"`
	ImportManifests     bool         `json:"import_manifests,omitempty"`
}

type ImportedProject struct {
	Project    string `json:"project"`
	SourcePath string `json:"source_path"`
}

type ImportedManifestSkip struct {
	Directory string `json:"directory"`
	Project   string `json:"project,omitempty"`
	Reason    string `json:"reason"`
	// ReasonCode/ReasonParams 是 Reason 的结构化伴生（discovery_import_skip_*）。
	ReasonCode   string         `json:"reason_code,omitempty"`
	ReasonParams map[string]any `json:"reason_params,omitempty"`
}

type ImportResult struct {
	Imported []ImportedProject      `json:"imported"`
	Skipped  []ImportedManifestSkip `json:"skipped"`
}

func BuildImportedManifest(item ImportItem, directory, sourcePath string) (*manifest.Manifest, error) {
	if !manifest.IsValidProjectName(item.Project) {
		return nil, NewValidationError("discovery_validate_project_name", "project", "只能包含小写字母、数字与连字符，并以字母数字开头", map[string]any{"project": item.Project})
	}
	if item.DisplayName == "" {
		return nil, NewValidationError("discovery_validate_display_name_empty", "display_name", "显示名不能为空", nil)
	}
	if item.Manager != "manual" && item.Manager != "aapanel" {
		return nil, NewValidationError("discovery_validate_manager_unsupported", "manager", "第 1 期仅支持 manual 或 aapanel 只读导入", map[string]any{"manager": item.Manager})
	}
	if item.Port < 1 || item.Port > 65535 {
		return nil, NewValidationError("discovery_validate_port_range", "port", "端口必须在 1-65535 之间", map[string]any{"port": item.Port})
	}
	if item.HealthPath == "" || item.HealthPath[0] != '/' {
		return nil, NewValidationError("discovery_validate_health_path", "health_path", "健康路径必须以 / 开头", map[string]any{"health_path": item.HealthPath})
	}
	status := item.HealthStatus
	if status == 0 {
		status = 200
	}
	if status < 100 || status > 599 {
		return nil, NewValidationError("discovery_validate_health_status_range", "health_status", "健康状态码必须在 100-599 之间", map[string]any{"health_status": status})
	}

	m := &manifest.Manifest{
		ManifestVersion: manifest.SchemaVersion,
		Kind:            "service",
		Project:         item.Project,
		DisplayName:     item.DisplayName,
		Group:           "ops",
		ServiceVersion:  "unknown",
		Runtime:         "baremetal",
		Facts: manifest.Facts{
			Ports: []manifest.Port{{Name: "http", Port: item.Port, Exposure: "loopback"}},
			Health: manifest.Health{HTTP: &manifest.HTTPProbe{
				PortName: "http", Path: item.HealthPath, ExpectStatus: status,
				TimeoutSeconds: 3, IntervalSeconds: 30, Retries: 3,
			}},
			DependsOn: []manifest.Dependency{},
			Migration: manifest.Migration{Mode: "none"},
			DataDirs:  []string{},
			Config:    []manifest.ConfigFile{},
		},
		Baremetal: manifest.Baremetal{
			Process: manifest.ProcessSpec{Manager: item.Manager},
			Install: manifest.InstallSpec{Root: directory, BinaryName: "unknown", KeepReleases: 5},
		},
		SourcePath: sourcePath,
	}
	if rep := manifest.ValidateAggregate([]*manifest.Manifest{m}, nil); !rep.OK() {
		// 聚合首条错误的中文文本原样保留；字典键尽量透传 manifest 伴生
		// 数组中的同下标条目（validate_ 前缀），缺登记时回退文本。
		e := NewValidationError("", "manifest", rep.Errors[0], nil)
		if len(rep.ErrorMessages) > 0 && rep.ErrorMessages[0].Code != "" {
			e.Code = rep.ErrorMessages[0].Code
			e.Params = rep.ErrorMessages[0].Params
		}
		return nil, e
	}
	return m, nil
}

// ValidationError 是导入/校验请求的字段级失败。Message 保持中文原文；
// Code/Params 为 i18n 伴生字段（discovery_validate_* 前缀，缺省时消费端
// 回退 Message）。
type ValidationError struct {
	Field   string         `json:"field"`
	Message string         `json:"message"`
	Code    string         `json:"code,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
}

// NewValidationError 构造带结构化字典键的字段级校验错误（Error() 文本不变）。
func NewValidationError(code, field, message string, params map[string]any) *ValidationError {
	return &ValidationError{Field: field, Message: message, Code: code, Params: params}
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

// UserError 是携带结构化文案的内部错误：Error() 返回中文原文（与旧
// fmt.Errorf 输出一致），Message 供伴生数组收录；Unwrap 保留错误链。
type UserError struct {
	Message models.Message
	Err     error
}

func (e *UserError) Error() string { return e.Message.Text }
func (e *UserError) Unwrap() error { return e.Err }

// userErr 构造带 code 的用户可见错误（text 为格式化后的中文原文）。
func userErr(code, text string, params map[string]any) *UserError {
	return &UserError{Message: models.Msg(code, text, params)}
}

// userErrWrap 构造带底层原因的用户可见错误（cause 进错误链与 params）。
func userErrWrap(code, text string, params map[string]any, cause error) *UserError {
	return &UserError{Message: models.Msg(code, text, params), Err: cause}
}

// addBlocker 同步追加候选阻断项的中文文本与结构化文案。
func (c *Candidate) addBlocker(code, text string, params map[string]any) {
	c.Blockers = append(c.Blockers, text)
	c.BlockerMessages = append(c.BlockerMessages, models.Msg(code, text, params))
}

// addError 同步追加根目录错误的中文文本与结构化文案（UserError 收录
// code+params，其余以纯回退条目保持同序）。
func (r *RootReport) addError(err error) {
	r.Errors = append(r.Errors, err.Error())
	var ue *UserError
	if errors.As(err, &ue) && ue.Message.Code != "" {
		r.ErrorMessages = append(r.ErrorMessages, ue.Message)
		return
	}
	r.ErrorMessages = append(r.ErrorMessages, models.Plain(err.Error()))
}
