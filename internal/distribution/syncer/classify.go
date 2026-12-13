package syncer

import (
	"errors"
	"strings"

	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
)

// Classify 把同步错误归入四类结果（auth/verification/connectivity/storage），
// 并映射到 MC-Contract error-codes.md 登记的 sync_run_* 明细码。
// 依据是本包与 client 包自产的错误文本（内部约定，集中在此处），
// 未知错误默认归 connectivity（同步主体是网络行为），保持可重试提示。
func Classify(err error) (class, detailCode string, retryable bool) {
	if err == nil {
		return model.SyncOutcomeOK, "", false
	}
	msg := strings.ToLower(err.Error())
	switch {
	// --- auth：凭据/身份被拒 ---
	case containsAny(msg, "-> 401", "-> 403", "node identity", "identity rejected", "signature check failed"):
		return model.SyncOutcomeAuth, mirror.SyncRunAuthRejected, false
	// --- verification：验证类失败（重试不解决） ---
	case containsAny(msg, "keyring signature", "no trust anchor", "trust anchor", "local trust anchor", "upstream served no keyring"):
		return model.SyncOutcomeVerification, mirror.SyncRunKeyringUntrusted, false
	case containsAny(msg, "manifest signature", "delivery signature", "unregistered project"):
		return model.SyncOutcomeVerification, mirror.SyncRunManifestSigInvalid, false
	case containsAny(msg, "digest", "sha256"):
		return model.SyncOutcomeVerification, mirror.SyncRunDigestMismatch, false
	case containsAny(msg, "sequence", "regress"):
		return model.SyncOutcomeVerification, mirror.SyncRunSequenceRegressed, false
	// --- storage：本地字节/容量 ---
	case errors.Is(err, store.ErrSizeCap), containsAny(msg, "size cap", "exceeds"):
		return model.SyncOutcomeStorage, mirror.SyncRunStageCapacityOverrun, false
	case containsAny(msg, "store:", "put blob", "publish", "mkdir", "rename", "write", "cursor"):
		return model.SyncOutcomeStorage, mirror.SyncRunPublishFailed, true
	// --- connectivity：上游不可达/传输中断 ---
	case containsAny(msg, "fetch sync changes", "connection refused", "no such host", "dial ", "tls", "timeout", "deadline exceeded", "eof", "unexpected status"):
		return model.SyncOutcomeConnectivity, mirror.SyncRunUpstreamUnreachable, true
	case containsAny(msg, "fetch:", "transfer", "blob"):
		return model.SyncOutcomeConnectivity, mirror.SyncRunTransferInterrupted, true
	default:
		return model.SyncOutcomeConnectivity, mirror.SyncRunUpstreamUnreachable, true
	}
}

// IsMissing 判断上游是否明确回答“没有这个条目”（404/不存在）。
// 与网络故障区分开：allow_missing_declared 只容忍明确缺失。
func IsMissing(err error) bool {
	if err == nil {
		return false
	}
	return containsAny(err.Error(), "-> 404", "no such version", "not found", "does not exist")
}

func containsAny(hay string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(hay, n) {
			return true
		}
	}
	return false
}
