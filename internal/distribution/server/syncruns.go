// sync run 生命周期：每轮同步（scheduled/manual/policy_apply/startup）都
// 落盘为持久运行记录，重启存活；节点同时至多一轮在飞运行（互斥），
// 重复触发返回活动记录并标 already_active。
// 面向运维的 JSON 面挂在主编排监听器 /api/v1/distribution/sync/runs。
package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/distribution/syncer"
	"HA-Cupbearer/internal/models"
)

// maxRunFailures 限制单条记录保留的失败明细条数（资源占用有界）。
const maxRunFailures = 20

func newSyncRunID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("run_%d", time.Now().UnixNano())
	}
	return "run_" + hex.EncodeToString(b[:])
}

// CurrentSyncRun 返回在飞运行快照（无在飞运行返回 nil）。
func (s *Server) CurrentSyncRun() *model.SyncRun {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.activeRun == nil || s.activeRun.State != model.SyncRunStateRunning {
		return nil
	}
	cp := *s.activeRun
	cp.AlreadyActive = true
	return &cp
}

// beginSyncRun 占用在飞槽位并落盘 running 记录。
// 第二个返回值 = 已有活动运行（互斥命中，返回活动记录副本）。
func (s *Server) beginSyncRun(trigger string, scope *model.SyncRunScope, forceFull bool, retryOf string) (*model.SyncRun, bool) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.activeRun != nil && s.activeRun.State == model.SyncRunStateRunning {
		cp := *s.activeRun
		cp.AlreadyActive = true
		return &cp, true
	}
	now := time.Now().UTC()
	lastSuccess := ""
	if !s.lastSuccess.IsZero() {
		lastSuccess = s.lastSuccess.Format(time.RFC3339)
	}
	run := &model.SyncRun{
		RunID:         newSyncRunID(),
		Active:        true,
		Trigger:       trigger,
		State:         model.SyncRunStateRunning,
		OutcomeClass:  model.SyncOutcomePending,
		StartedAt:     now.Format(time.RFC3339Nano),
		Upstream:      s.cfg.Mirror.UpstreamBaseURL,
		ForceFull:     forceFull,
		RetryOf:       retryOf,
		LastSuccessAt: lastSuccess,
	}
	if scope != nil && (len(scope.Projects) > 0 || len(scope.Channels) > 0) {
		run.Scope = scope
	}
	if s.store != nil {
		if err := s.store.PutSyncRun(run); err != nil {
			log.Printf("cupbearer distribution: persist sync run %s: %v", run.RunID, err)
		}
	}
	s.activeRun = run
	cp := *run
	return &cp, false
}

// runSyncNow 同步执行一轮并终结记录（后台循环用；调用方在独立协程）。
func (s *Server) runSyncNow(ctx context.Context, trigger string, scope *model.SyncRunScope, forceFull bool, retryOf string) (*model.SyncRun, bool) {
	run, already := s.beginSyncRun(trigger, scope, forceFull, retryOf)
	if already {
		return run, true
	}
	s.executeSyncRun(ctx, run.RunID)
	s.runMu.Lock()
	final := s.activeRun
	s.runMu.Unlock()
	if final != nil && final.RunID == run.RunID {
		cp := *final
		return &cp, false
	}
	if final == nil && s.store != nil {
		if persisted, err := s.store.GetSyncRun(run.RunID); err == nil && persisted != nil {
			return persisted, false
		}
	}
	return run, false
}

// executeSyncRun 执行注入的同步器并终结对应记录。
func (s *Server) executeSyncRun(ctx context.Context, runID string) {
	s.runMu.Lock()
	run := s.activeRun
	s.runMu.Unlock()
	if run == nil || run.RunID != runID || s.OnSyncOnce == nil {
		return
	}
	outcome, err := s.OnSyncOnce(ctx, model.SyncOptions{Scope: run.Scope, ForceFull: run.ForceFull})
	if err != nil {
		outcome = nil
	} else if outcome == nil {
		outcome = &model.SyncOutcome{}
	}
	s.finalizeSyncRun(run, outcome, err)
}

// finalizeSyncRun 依据结果分类终结运行：state、outcome_class、计数、
// 失败明细、耗时；持久化并释放在飞槽位。
func (s *Server) finalizeSyncRun(run *model.SyncRun, outcome *model.SyncOutcome, runErr error) {
	now := time.Now().UTC()
	started, _ := time.Parse(time.RFC3339Nano, run.StartedAt)
	run.DurationMS = now.Sub(started).Milliseconds()
	run.FinishedAt = now.Format(time.RFC3339Nano)
	run.Active = false

	counts := &model.SyncRunCounts{}
	if outcome != nil {
		counts.Applied = outcome.Applied
		counts.Unchanged = outcome.Unchanged + outcome.BlobsPresent
		counts.Failed = len(outcome.Failures)
		for _, f := range outcome.Failures {
			switch f.OutcomeClass {
			case model.SyncOutcomeAuth:
				counts.Auth++
			case model.SyncOutcomeVerification:
				counts.Verification++
			case model.SyncOutcomeConnectivity:
				counts.Connectivity++
			case model.SyncOutcomeStorage:
				counts.Storage++
			}
		}
		run.Counts = counts
		run.Progress = &model.SyncRunProgress{
			ItemsTotal:  outcome.ItemsTotal,
			ItemsDone:   outcome.Applied + outcome.Removed + outcome.BlobsFetched,
			BytesPulled: outcome.BytesPulled,
		}
		failures := outcome.Failures
		if len(failures) > maxRunFailures {
			// 明细有界：超出部分仍计入 counts.failed。
			run.DetailParams = mergeParams(run.DetailParams, map[string]any{"failures_truncated": len(failures) - maxRunFailures})
			failures = failures[:maxRunFailures]
		}
		run.Failures = failures
	}

	switch {
	case runErr != nil:
		run.State = model.SyncRunStateFailed
		class, code, retryable := syncer.Classify(runErr)
		run.OutcomeClass = class
		run.Detail = runErr.Error()
		run.DetailCode = code
		run.DetailParams = mergeParams(run.DetailParams, map[string]any{"retryable": retryable})
	case outcome != nil && len(outcome.Failures) > 0:
		run.State = model.SyncRunStatePartial
		run.OutcomeClass = model.SyncOutcomePartial
		run.DetailCode = mirror.SyncRunPartial
		run.Detail = fmt.Sprintf("%d item(s) failed while the run otherwise completed", len(outcome.Failures))
	default:
		run.State = model.SyncRunStateSucceeded
		run.OutcomeClass = model.SyncOutcomeOK
		s.mu.Lock()
		s.lastSync = now
		s.mu.Unlock()
		run.ReclaimableBytes = 0
	}
	if run.State == model.SyncRunStateSucceeded {
		s.runMu.Lock()
		s.lastSuccess = now
		s.runMu.Unlock()
	} else {
		log.Printf("cupbearer distribution: sync run %s (%s): %s: %s", run.RunID, run.Trigger, run.DetailCode, run.Detail)
	}

	s.runMu.Lock()
	s.activeRun = nil
	s.runMu.Unlock()
	if s.store != nil {
		if err := s.store.PutSyncRun(run); err != nil {
			log.Printf("cupbearer distribution: finalize sync run %s: %v", run.RunID, err)
		}
	}
}

func mergeParams(base map[string]any, extra map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range extra {
		base[k] = v
	}
	return base
}

// --- 运维 JSON 面（主编排监听器，operatorAuth 之后） ---

// registrationSupported 报告本节点是否提供下游登记面。
// 登记面由管理令牌授权：没有管理令牌就没有登记面，运维需要的是
// "为什么这里登记不了孩子"的理由，而不是一张空的登记表。
func (s *Server) registrationSupported() bool {
	switch s.cfg.Node.Role {
	case "root", "mirror":
	default:
		return false
	}
	return s.creds.AdminToken != ""
}

// mirrorOnlyOperatorRefusal 统一 mirror 前置检查。
func (s *Server) mirrorOnlyOperatorRefusal(c *gin.Context) bool {
	if s.cfg.Node.Role != "mirror" {
		mirrorRefusal(c, http.StatusConflict, "mirror_not_configured",
			"this node has no upstream configured; there is nothing to sync",
			map[string]any{"role": s.cfg.Node.Role})
		return false
	}
	return true
}

// mirrorRefusal 输出精确登记的 DeployRefusal 码（绕过 abortMsg 的
// 状态码映射，保持 message 语义按契约登记）。
func mirrorRefusal(c *gin.Context, status int, code, message string, params map[string]any) {
	c.Header("X-Error-Code", code)
	body := gin.H{"success": false, "code": code, "message": message}
	if len(params) > 0 {
		body["params"] = params
	}
	c.AbortWithStatusJSON(status, body)
}

// ListSyncRuns 分页读取持久同步历史（GET /api/v1/distribution/sync/runs）。
func (s *Server) ListSyncRuns(c *gin.Context) {
	c.Set(operatorRequest, true)
	runs, err := s.store.ListSyncRuns()
	if err != nil {
		mirrorRefusal(c, http.StatusServiceUnavailable, "catalog_index_unavailable",
			"sync run history is unreadable on this node", map[string]any{"reason": err.Error()})
		return
	}
	state := c.Query("state")
	oc := c.Query("outcome_class")
	project := c.Query("project")
	if state != "" {
		switch state {
		case model.SyncRunStateRunning, model.SyncRunStateSucceeded, model.SyncRunStatePartial, model.SyncRunStateFailed:
		default:
			mirrorRefusal(c, http.StatusBadRequest, "invalid_request", "unknown sync run state filter", map[string]any{"state": state})
			return
		}
	}
	switch oc {
	case "", model.SyncOutcomePending, model.SyncOutcomeOK, model.SyncOutcomePartial, model.SyncOutcomeAuth,
		model.SyncOutcomeVerification, model.SyncOutcomeConnectivity, model.SyncOutcomeStorage:
	default:
		mirrorRefusal(c, http.StatusBadRequest, "invalid_request", "unknown outcome_class filter", map[string]any{"outcome_class": oc})
		return
	}
	limit := 50
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			mirrorRefusal(c, http.StatusBadRequest, "invalid_request", "limit must be 1..500", map[string]any{"limit": v})
			return
		}
		limit = n
	}
	offset := 0
	if v := c.Query("cursor"); v != "" {
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			mirrorRefusal(c, http.StatusBadRequest, "invalid_request", "cursor is malformed", nil)
			return
		}
		if offset, err = strconv.Atoi(string(decoded)); err != nil || offset < 0 {
			mirrorRefusal(c, http.StatusBadRequest, "invalid_request", "cursor is malformed", nil)
			return
		}
	}

	var filtered []*model.SyncRun
	for _, r := range runs {
		if state != "" && r.State != state {
			continue
		}
		if oc != "" && r.OutcomeClass != oc {
			continue
		}
		if project != "" && !scopeHasProject(r.Scope, project) {
			continue
		}
		filtered = append(filtered, r)
	}
	// 契约要求历史最新在前；store 的落盘顺序是升序，这里整体倒装。
	for i, j := 0, len(filtered)-1; i < j; i, j = i+1, j-1 {
		filtered[i], filtered[j] = filtered[j], filtered[i]
	}
	total := len(filtered)
	page := []*model.SyncRun{}
	if offset < total {
		page = append(page, filtered[offset:]...)
	}
	next := ""
	if offset+limit < total {
		next = base64.StdEncoding.EncodeToString([]byte(strconv.Itoa(offset + limit)))
	}
	pageObj := gin.H{
		"runs":        page,
		"next_cursor": next,
		"total":       total,
	}
	if active := s.CurrentSyncRun(); active != nil {
		pageObj["active_run_id"] = active.RunID
	} else {
		pageObj["active_run_id"] = nil
	}
	operatorSuccessStatus(c, http.StatusOK, models.Msg("dist_sync_runs_listed", "sync run history listed", nil), pageObj)
}

func scopeHasProject(scope *model.SyncRunScope, project string) bool {
	// 无范围 = 全节点运行，任何项目都被覆盖。
	if scope == nil || len(scope.Projects) == 0 {
		return true
	}
	for _, p := range scope.Projects {
		if p == project {
			return true
		}
	}
	return false
}

// StartSyncRun 触发/重试一轮同步（POST /api/v1/distribution/sync/runs）。
// 在飞互斥：重复触发返回活动运行（200, already_active）而非并发执行。
func (s *Server) StartSyncRun(c *gin.Context) {
	c.Set(operatorRequest, true)
	if !s.mirrorOnlyOperatorRefusal(c) {
		return
	}
	var body struct {
		Scope       *model.SyncRunScope `json:"scope"`
		RetryFailed bool                `json:"retry_failed"`
		ForceFull   bool                `json:"force_full"`
	}
	if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
		mirrorRefusal(c, http.StatusBadRequest, "invalid_json_body",
			"sync run request body is malformed", map[string]any{"detail": err.Error()})
		return
	}
	if body.Scope != nil {
		for i, ch := range body.Scope.Channels {
			if !store.ValidChannel(ch) {
				mirrorRefusal(c, http.StatusBadRequest, "mirror_policy_invalid",
					"unsupported channel in sync scope", map[string]any{
						"field":  fmt.Sprintf("scope.channels[%d]", i),
						"reason": "channel must be release, candidate or ci",
					})
				return
			}
		}
		for i, p := range body.Scope.Projects {
			if p == "" || !store.VersionRe.MatchString(p) {
				mirrorRefusal(c, http.StatusBadRequest, "mirror_policy_invalid",
					"invalid project name in sync scope", map[string]any{
						"field":  fmt.Sprintf("scope.projects[%d]", i),
						"reason": "project name must be a URL-safe identifier",
					})
				return
			}
		}
	}
	if !s.cfg.MirrorSyncEnabled() {
		mirrorRefusal(c, http.StatusConflict, "mirror_not_configured",
			"mirror sync is disabled by configuration on this node", map[string]any{"role": s.cfg.Node.Role, "enabled": false})
		return
	}
	if s.OnSyncOnce == nil {
		mirrorRefusal(c, http.StatusServiceUnavailable, "mirror_not_configured",
			"no syncer is wired on this node", map[string]any{"role": s.cfg.Node.Role})
		return
	}

	retryOf := ""
	if body.RetryFailed {
		retryOf = s.lastFailedRunID()
	}
	run, already := s.beginSyncRun(model.SyncTriggerManual, body.Scope, body.ForceFull, retryOf)
	if already {
		run.DetailCode = mirror.SyncRunAlreadyActive
		operatorSuccessStatus(c, http.StatusOK, models.Msg("dist_sync_run_already_active", "a sync run is already in flight on this node", nil),
			gin.H{"run": run, "already_active": true})
		return
	}
	go s.executeSyncRun(context.Background(), run.RunID)
	operatorSuccessStatus(c, http.StatusAccepted, models.Msg("dist_sync_run_started", "sync run started", nil),
		gin.H{"run": run, "already_active": false})
}

// lastFailedRunID 返回最近一次非成功运行的 id（重试标注用）。
func (s *Server) lastFailedRunID() string {
	runs, err := s.store.ListSyncRuns()
	if err != nil {
		return ""
	}
	for _, r := range runs {
		if r.State == model.SyncRunStateFailed || r.State == model.SyncRunStatePartial {
			return r.RunID
		}
	}
	return ""
}

// NextRunAt 估算下一轮计划同步时间（策略视图 next_run_at 用）。
func (s *Server) NextRunAt() string {
	s.runMu.Lock()
	active := s.activeRun
	s.runMu.Unlock()
	if active != nil && active.State == model.SyncRunStateRunning {
		return ""
	}
	if !s.cfg.MirrorSyncEnabled() {
		return ""
	}
	interval := time.Duration(s.cfg.EffectiveSyncInterval()) * time.Second
	s.runMu.Lock()
	base := s.lastSuccess
	s.runMu.Unlock()
	if base.IsZero() {
		base = time.Now().UTC().Add(-interval)
	}
	return base.Add(interval).UTC().Format(time.RFC3339)
}
