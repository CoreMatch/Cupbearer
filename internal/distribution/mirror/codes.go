// Package mirror 收敛镜像运维面的稳定错误码与策略模型。
//
// 这里的码是 MC-Contract/docs/api/error-codes.md 中 `mirror_*` 前缀组的
// 权威清单（契约 1.20.0/1.21.0，行为权威是规格 §4）。运维 JSON 面
// （/api/v1/distribution/...）与策略读写都以这些常量下发 DeployRefusal.code
// 与 X-Error-Code 头，禁止就地自造新码。
package mirror

// 前置状态类：本节点根本不是一台可同步的镜像。
const (
	// NotConfigured 表示本节点没有上游（不是 mirror 角色）。
	// GET .../mirror/policy 用 404，POST 触发/写面用 409。
	NotConfigured = "mirror_not_configured"
	// ManagedExternally 表示节点配置由外部部署器/文件管理，策略只读。
	// 参数 source（配置归属）、field（出错字段）。
	ManagedExternally = "mirror_managed_externally"
)

// 策略读写类：一次具体的提案不被接受。
const (
	// PolicyInvalid 是提案值无法安装（周期低于下限、渠道不在
	// release/candidate/ci 之内、预算为负、本节点不管理该字段）。
	// 参数 field、reason。
	PolicyInvalid = "mirror_policy_invalid"
	// PolicyPreviewStale 表示生效策略自预览以来已移动。
	// 参数 expected、actual。
	PolicyPreviewStale = "mirror_policy_preview_stale"
	// PolicyDigestMismatch 表示 preview_digest 匹配不上本节点为当前
	// 策略签发的任何预览（重放或跨节点搬运）。参数 preview_digest。
	PolicyDigestMismatch = "mirror_policy_digest_mismatch"
	// ResyncRequired 表示改动需要重建/重取本地内容才能兑现；节点不会
	// 擅自删库，运维显式重跑。参数 projects、bytes。
	ResyncRequired = "mirror_resync_required"
)

// 下游登记类：本节点作为父级时的能力与查询。
const (
	// RegistrationUnsupported 表示本节点不接受下游登记（不是根/镜像层级）。
	// 参数 role。
	RegistrationUnsupported = "mirror_registration_unsupported"
	// DownstreamNodeNotFound 表示按 node id 找不到已登记节点（或它已被
	// 遗忘）。参数 node。
	DownstreamNodeNotFound = "mirror_downstream_node_not_found"
)

// 同步运行明细码（`sync_run_*` 前缀组）：运行记录、失败条目与
// MirrorPolicyView.upstream.last_error_code 的 detail_code 只取这里的值。
// 归类逻辑在 internal/distribution/syncer/classify.go。
const (
	SyncRunAuthRejected         = "sync_run_auth_rejected"
	SyncRunKeyringUntrusted     = "sync_run_keyring_untrusted"
	SyncRunManifestSigInvalid   = "sync_run_manifest_signature_invalid"
	SyncRunDigestMismatch       = "sync_run_digest_mismatch"
	SyncRunSequenceRegressed    = "sync_run_sequence_regressed"
	SyncRunUpstreamUnreachable  = "sync_run_upstream_unreachable"
	SyncRunTransferInterrupted  = "sync_run_transfer_interrupted"
	SyncRunStageCapacityOverrun = "sync_run_stage_capacity_exceeded"
	SyncRunPublishFailed        = "sync_run_publish_failed"
	SyncRunAlreadyActive        = "sync_run_already_active"
	SyncRunPartial              = "sync_run_partial"
)

// SyncRunCodes 是同步运行记录里 detail_code 允许出现的全部取值。
var SyncRunCodes = []string{
	SyncRunAuthRejected,
	SyncRunKeyringUntrusted,
	SyncRunManifestSigInvalid,
	SyncRunDigestMismatch,
	SyncRunSequenceRegressed,
	SyncRunUpstreamUnreachable,
	SyncRunTransferInterrupted,
	SyncRunStageCapacityOverrun,
	SyncRunPublishFailed,
	SyncRunAlreadyActive,
	SyncRunPartial,
}
