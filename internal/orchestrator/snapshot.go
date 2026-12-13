// 回滚快照（规格 §9）：部署/回滚替换前捕获受保护路径（facts.data_dirs +
// facts.config）的自含基线，存 Cupbearer 存储目录，作为 accepted-state
// 身份的字节归属。本文件当前为 Phase 1 的最小捕获接口；完整目录账本、
// 四端点服务与保留/到期逻辑见后续扩展（同文件演进，不改部署流水线）。
package orchestrator

import (
	"HA-Cupbearer/internal/manifest"
)

// SnapshotStatus 是快照可用性状态（契约 SnapshotAvailability）。
type SnapshotStatus string

const (
	SnapshotAvailable   SnapshotStatus = "available"
	SnapshotExpired     SnapshotStatus = "expired"
	SnapshotDeleted     SnapshotStatus = "deleted"
	SnapshotMissing     SnapshotStatus = "missing"
	SnapshotSkipped     SnapshotStatus = "skipped"
	SnapshotUnavailable SnapshotStatus = "partial"
)

// snapshotOutcome 是一次捕获的结果（进运行记录字段）。
type snapshotOutcome struct {
	ID             string
	Status         SnapshotStatus
	ProtectedPaths []string
	Err            error
}

func (s snapshotOutcome) detailLine() string {
	if s.Err != nil {
		return "snapshot capture failed"
	}
	if s.ID == "" {
		return "snapshot skipped (" + string(s.Status) + ")"
	}
	return "captured " + s.ID + " (" + string(s.Status) + ", " + itoa(len(s.ProtectedPaths)) + " paths)"
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}

// captureSnapshotTx 在事务中捕获受保护路径基线。Phase 1：捕获器未接线时
// 返回 skipped（不产生伪 ID，不阻断流程）；Phase 2 起产出真实快照并
// 绑定事务 journal。
func (o *Orchestrator) captureSnapshotTx(m *manifest.Manifest, eff effective, tx *txHandle, reason, version, baseline, trigger string) snapshotOutcome {
	return snapshotOutcome{Status: SnapshotSkipped}
}
