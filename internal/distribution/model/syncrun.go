package model

// 同步运行记录（mirror sync run）。
//
// 每轮同步（含触发来源）都落盘为一条 SyncRun，重启存活、分页可读；
// 字段与 MC-Contract ha-cupbearer.yaml 的 SyncRun schema 对齐。

// 触发来源枚举。
const (
	SyncTriggerScheduled   = "scheduled"    // 周期轮询
	SyncTriggerManual      = "manual"       // 运维显式触发
	SyncTriggerPolicyApply = "policy_apply" // 策略应用联动
	SyncTriggerStartup     = "startup"      // 进程启动后的首轮引导
)

// 运行状态枚举。
const (
	SyncRunStateRunning   = "running"
	SyncRunStateSucceeded = "succeeded"
	SyncRunStatePartial   = "partial"
	SyncRunStateFailed    = "failed"
)

// 结果分类枚举（outcome_class）。
const (
	SyncOutcomePending      = "pending"
	SyncOutcomeOK           = "ok"
	SyncOutcomePartial      = "partial"
	SyncOutcomeAuth         = "auth"
	SyncOutcomeVerification = "verification"
	SyncOutcomeConnectivity = "connectivity"
	SyncOutcomeStorage      = "storage"
)

// SyncRunScope 是一次运行的可选范围（项目/渠道子集）。
type SyncRunScope struct {
	Projects []string `json:"projects,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

// Matches 判断版本引用是否落在范围内；空范围 = 全部。
func (s *SyncRunScope) Matches(project, channel string) bool {
	if s == nil {
		return true
	}
	if len(s.Projects) > 0 {
		ok := false
		for _, p := range s.Projects {
			if p == project {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if len(s.Channels) > 0 {
		ok := false
		for _, ch := range s.Channels {
			if ch == channel {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// SyncRunProgress 是运行进度快照。
type SyncRunProgress struct {
	ItemsTotal  int   `json:"items_total,omitempty"`
	ItemsDone   int   `json:"items_done"`
	BytesPulled int64 `json:"bytes_pulled"`
}

// SyncRunCounts 是结果分类计数。
type SyncRunCounts struct {
	Applied      int `json:"applied"`
	Unchanged    int `json:"unchanged"`
	Failed       int `json:"failed"`
	Auth         int `json:"auth"`
	Verification int `json:"verification"`
	Connectivity int `json:"connectivity"`
	Storage      int `json:"storage"`
}

// SyncRunFailure 是单条目失败记录（带分类与可重试标注）。
type SyncRunFailure struct {
	Project      string         `json:"project,omitempty"`
	Channel      string         `json:"channel,omitempty"`
	Version      string         `json:"version,omitempty"`
	Platform     string         `json:"platform,omitempty"`
	OutcomeClass string         `json:"outcome_class,omitempty"`
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
	Retryable    bool           `json:"retryable"`
}

// SyncRun 是一轮同步的持久化运行记录。
type SyncRun struct {
	RunID         string           `json:"run_id"`
	Active        bool             `json:"active"`
	AlreadyActive bool             `json:"already_active,omitempty"`
	Trigger       string           `json:"trigger"`
	State         string           `json:"state"`
	OutcomeClass  string           `json:"outcome_class"`
	StartedAt     string           `json:"started_at"`
	FinishedAt    string           `json:"finished_at,omitempty"`
	DurationMS    int64            `json:"duration_ms,omitempty"`
	RetryOf       string           `json:"retry_of,omitempty"`
	ForceFull     bool             `json:"force_full,omitempty"`
	Upstream      string           `json:"upstream_base_url,omitempty"`
	Scope         *SyncRunScope    `json:"scope,omitempty"`
	Progress      *SyncRunProgress `json:"progress,omitempty"`
	Counts        *SyncRunCounts   `json:"counts,omitempty"`
	Failures      []SyncRunFailure `json:"failures,omitempty"`
	Detail        string           `json:"detail,omitempty"`
	DetailCode    string           `json:"detail_code,omitempty"`
	DetailParams  map[string]any   `json:"detail_params,omitempty"`
	LastSuccessAt string           `json:"last_success_at,omitempty"`
	// ReclaimableBytes 仅用于 partial：本次可回收字节的估计。
	ReclaimableBytes int64 `json:"reclaimable_bytes,omitempty"`
}

// SyncOptions 是 OnSyncOnce 注入点的运行参数。
type SyncOptions struct {
	Scope     *SyncRunScope
	ForceFull bool
}

// SyncOutcome 是一次同步执行的量化结果（由注入的同步器返回）。
type SyncOutcome struct {
	Applied      int
	Unchanged    int
	Removed      int
	BlobsFetched int
	BlobsPresent int
	BytesPulled  int64
	ItemsTotal   int
	Failures     []SyncRunFailure
}
