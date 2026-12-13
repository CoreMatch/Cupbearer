// 裸机存储后端（契约 1.19.0 / 规格 §11）：本期只把 ordinary_dir（同卷
// rename 原子替换 + 常规目录）作为受支持后端实装；overlayfs / CoW(reflink)
// 只登记枚举、按探测如实返回 unsupported 与原因（能力协商失败走降级，
// 不把能力探测变成硬错误）。
package orchestrator

import (
	"HA-Cupbearer/internal/manifest"
)

// BackendName 是裸机部署后端标识（契约 StorageBackend 枚举，逐一对齐；
// 本期只实装 ordinary_dir，其余为登记的枚举位）。
type BackendName string

const (
	BackendOrdinaryDir         BackendName = "ordinary_dir"
	BackendOverlayfs           BackendName = "overlayfs"
	BackendReflink             BackendName = "reflink"
	BackendBtrfsSubvolume      BackendName = "btrfs_subvolume"
	BackendApfsClone           BackendName = "apfs_clone"
	BackendRefsBlockClone      BackendName = "refs_block_clone"
	BackendVSSConsistentSource BackendName = "vss_consistent_source"
	BackendZfsClone            BackendName = "zfs_clone"
)

// knownBackends 是契约词表全集（配置校验用：未知值直接拒绝，不静默降级）。
func knownBackends() []BackendName {
	return []BackendName{BackendOrdinaryDir, BackendOverlayfs, BackendReflink,
		BackendBtrfsSubvolume, BackendApfsClone, BackendRefsBlockClone,
		BackendVSSConsistentSource, BackendZfsClone}
}

// Backend* 是后端探测稳定码（MC-Contract/docs/api/error-codes.md 的
// `backend_*` 组，权威清单即本文件；只使用已登记取值）。
const (
	BackendCapabilityUnsupported = "backend_capability_unsupported"
	BackendMountDenied           = "backend_mount_denied"
	BackendSameVolumeRequired    = "backend_same_volume_required"
	BackendStorageExhausted      = "backend_storage_exhausted"
	BackendProbeFailed           = "backend_probe_failed"
	BackendReadbackMismatch      = "backend_readback_mismatch"
	BackendMetadataUnsupported   = "backend_metadata_unsupported"
)

// implementedBackend 报告后端是否本期实装（ordinary_dir 之外的原生加速
// 只登记枚举：选中它们在 preflight 以 unsupported 阻断，而不是悄悄换后端）。
func implementedBackend(b string) bool {
	return BackendName(b) == BackendOrdinaryDir
}

// backendFor 返回本次部署使用的后端：per-target 选择（config 覆盖）
// 优先，缺省 ordinary_dir。overlayfs/reflink 未实装，选择它们会被
// preflight 阻断（unsupported），ordinary_dir 永远可用。
func (o *Orchestrator) backendFor(m *manifest.Manifest, eff effective) string {
	if o.cfg != nil {
		if b := o.cfg.Orchestration.BaremetalBackend[m.Project]; b != "" {
			return b
		}
		if b := o.cfg.Orchestration.BaremetalBackend["*"]; b != "" {
			return b
		}
	}
	return string(BackendOrdinaryDir)
}
