package delivery

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"HA-Cupbearer/internal/orchestrator"
)

// applyOnce 应用一次（不含按需发现，见 Apply）：先重新推导计划并核对批准
// 绑定（现实漂移即撤销批准、要求重新批准），再按计划顺序执行。变更前的
// 前置条件复核就是这次重新推导——版本、端口、依赖、面板归属与适配器能力
// 全部重新核对一遍。校验同步完成（拒绝即 400/409），执行异步进行，调用方
// 拿到的执行记录初始为 running。
//
// 锁纪律：短锁取记录与基线快照并做预检 → 释放 → 锁外推导（可达数十秒的
// 网络往返）→ 短锁重载、复核（单飞、状态、摘要）后落盘并提交执行。
func (s *Service) applyOnce(ctx context.Context, id, caller string) (*Execution, error) {
	s.mu.Lock()
	rec, err := s.load(id)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	baseline, err := s.store.Baseline()
	busy := s.applying || s.engine.RunInProgress()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := applyGate(rec, busy); err != nil {
		return nil, err
	}

	plan, err := s.derivePlan(ctx, rec, baseline)
	if err != nil {
		return nil, err
	}

	// 短锁重载复核：推导期间别的调用（或自动应用）可能已经动过这条记录，
	// 也可能抢先进入了应用单飞；一切以重新读出的记录为准。
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err = s.load(id)
	if err != nil {
		return nil, err
	}
	if err := applyGate(rec, s.applying || s.engine.RunInProgress()); err != nil {
		return nil, err
	}

	// 现实漂移：重新推导的计划与已批准的摘要不一致 → 撤销批准并要求重新批准。
	if rec.Approval.Approved && rec.Approval.PlanDigest != plan.PlanDigest {
		previous := rec.Approval.PlanDigest
		rec.Plan = plan
		rec.RequiresHumanApproval = true
		s.disposition(rec, plan)
		rec.Policy.setPending(
			fmt.Sprintf("reality drifted from the baseline: the plan changed from %s to %s since it was approved; a new approval is required",
				shortDigest(previous), shortDigest(plan.PlanDigest)),
			"delivery_plan_drifted",
			map[string]any{"previous_plan_digest": previous, "plan_digest": plan.PlanDigest})
		if err := s.store.Save(rec); err != nil {
			return nil, err
		}
		return nil, &ErrRefused{
			Reason:  fmt.Sprintf("plan changed since it was approved (drift); approval invalidated, re-approve plan %s", plan.PlanDigest),
			Current: plan.PlanDigest,
			Drift:   true,
		}
	}
	if len(plan.Blockers) > 0 {
		rec.Plan = plan
		s.disposition(rec, plan)
		if err := s.store.Save(rec); err != nil {
			return nil, err
		}
		return nil, &ErrRefused{Reason: "plan is blocked and cannot be applied: " + plan.Blockers[0]}
	}
	if !rec.Approval.Approved {
		rec.Plan = plan
		rec.Approval.Required = true
		rec.State = StatePendingApproval
		rec.Policy.setPending(
			fmt.Sprintf("plan %s is not approved; approve it with this plan_digest before applying", shortDigest(plan.PlanDigest)),
			"delivery_awaiting_approval",
			map[string]any{"plan_digest": plan.PlanDigest})
		if err := s.store.Save(rec); err != nil {
			return nil, err
		}
		return nil, &ErrRefused{Reason: "plan is not approved", Current: plan.PlanDigest}
	}

	// 续跑：同一计划若有未结束的执行记录，沿用它（已成功的步骤按执行 ID 跳过）。
	exec := s.resumeOrCreateExecution(rec, plan)
	rec.Plan = plan
	rec.State = StateApplying
	rec.Policy.clearPending()
	if err := s.store.Save(rec); err != nil {
		return nil, err
	}
	s.applying = true
	snapshot := exec
	execID := exec.ID
	// s.mu 由 defer 释放；执行在锁外异步进行（execute 自己按步短锁落盘）。
	go s.execute(id, execID)
	return &snapshot, nil
}

// applyGate 是应用前的廉价预检，不含任何网络往返：策略拒绝、已拒绝、
// 单飞占用（ErrBusy）与已应用依次判定，判定顺序即对外错误码的顺序。
// 调用方必须持有 s.mu（busy 由 s.applying || engine.RunInProgress() 就地算出），
// 但只读 rec、不落盘。
func applyGate(rec *Record, busy bool) error {
	switch rec.Policy.Decision {
	case DecisionRegisterOnly, DecisionReject:
		return &ErrRefused{Reason: fmt.Sprintf("policy decision %q refuses the apply of delivery %s", rec.Policy.Decision, rec.DeliveryID)}
	}
	if rec.State == StateRejected {
		return &ErrRefused{Reason: fmt.Sprintf("delivery %s was rejected: %s", rec.DeliveryID, rec.Policy.PendingReason)}
	}
	if busy {
		return ErrBusy
	}
	if rec.State == StateApplied {
		return &ErrRefused{Reason: fmt.Sprintf("delivery %s is already applied", rec.DeliveryID)}
	}
	return nil
}

// resumeOrCreateExecution 找到同一计划未结束的执行记录（续跑）或新建一条。
func (s *Service) resumeOrCreateExecution(rec *Record, plan *Plan) Execution {
	for _, exec := range rec.Executions {
		if exec.State == "running" && exec.PlanDigest == plan.PlanDigest {
			return exec
		}
	}
	exec := Execution{
		ID:         newExecutionID(rec),
		PlanDigest: plan.PlanDigest,
		State:      "running",
		StartedAt:  time.Now(),
		Notes:      []string{fmt.Sprintf("preconditions re-validated before execution against plan %s", plan.PlanDigest)},
	}
	rec.Executions = append(rec.Executions, exec)
	return exec
}

// newExecutionID 生成不与既有记录冲突的执行 ID。
func newExecutionID(rec *Record) string {
	base := time.Now().Format("20060102-150405")
	id := base
	for i := 2; ; i++ {
		used := false
		for _, exec := range rec.Executions {
			if exec.ID == id {
				used = true
				break
			}
		}
		if !used {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
}

// execute 按计划顺序执行步骤，逐条落盘；任何一步失败即停，绝不把失败步骤
// 记成成功。应用单飞：同一时刻只有一个执行在进行。
func (s *Service) execute(id, execID string) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	defer func() {
		s.mu.Lock()
		s.applying = false
		s.mu.Unlock()
	}()
	ctx := context.Background()

	s.mu.Lock()
	rec, err := s.load(id)
	if err != nil {
		s.mu.Unlock()
		log.Printf("delivery: execute %s: %v", id, err)
		return
	}
	plan := rec.Plan
	idx := executionIndex(rec, execID)
	if plan == nil || idx < 0 {
		s.mu.Unlock()
		log.Printf("delivery: execute %s: no plan or execution record", id)
		return
	}
	steps := append([]Step(nil), plan.Steps...)
	digest := plan.PlanDigest
	s.mu.Unlock()

	runs := map[string]*orchestrator.Run{}
	s.seedRuns(runs, rec, steps)
	for i, step := range steps {
		stepID := stepExecutionID(digest, i, step)

		s.mu.Lock()
		rec, err = s.load(id)
		if err != nil {
			s.mu.Unlock()
			log.Printf("delivery: execute %s: %v", id, err)
			return
		}
		prior := succeededStep(rec, stepID)
		s.mu.Unlock()

		var result ExecutionStep
		if prior != "" {
			// 幂等：同一计划同一步骤已成功过（重试事件、续跑）——绝不重放。
			result = ExecutionStep{
				ID:           stepID,
				Name:         step.Name,
				OK:           true,
				Detail:       "already executed successfully in execution " + prior + "; skipped",
				DetailCode:   "delivery_step_already_executed",
				DetailParams: map[string]any{"execution_id": prior},
			}
		} else {
			result = s.runStep(ctx, step, stepID, digest, runs)
		}

		s.mu.Lock()
		rec, err = s.load(id)
		if err != nil {
			s.mu.Unlock()
			log.Printf("delivery: execute %s: %v", id, err)
			return
		}
		idx = executionIndex(rec, execID)
		if idx < 0 {
			s.mu.Unlock()
			log.Printf("delivery: execute %s: execution %s vanished", id, execID)
			return
		}
		rec.Executions[idx].Steps = append(rec.Executions[idx].Steps, result)
		if !result.OK {
			failure := fmt.Sprintf("step %s failed: %s", step.Name, result.Detail)
			rec.Executions[idx].State = "failed"
			now := time.Now()
			rec.Executions[idx].FinishedAt = &now
			rec.State = StateFailed
			reason := failure
			if step.ManualRecovery {
				reason += "; this step cannot be rolled back automatically: an operator must recover"
			}
			rec.Policy.setPending(reason, "delivery_apply_failed",
				map[string]any{"execution_id": execID, "step": step.Name, "manual_recovery": step.ManualRecovery})
			if err := s.store.Save(rec); err != nil {
				log.Printf("delivery: save %s: %v", id, err)
			}
			s.mu.Unlock()
			return
		}
		if err := s.store.Save(rec); err != nil {
			log.Printf("delivery: save %s: %v", id, err)
		}
		s.mu.Unlock()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err = s.load(id)
	if err != nil {
		log.Printf("delivery: execute %s: %v", id, err)
		return
	}
	idx = executionIndex(rec, execID)
	if idx < 0 {
		return
	}
	now := time.Now()
	rec.Executions[idx].State = "done"
	rec.Executions[idx].FinishedAt = &now
	rec.State = StateApplied
	rec.Policy.clearPending()
	if err := s.store.Save(rec); err != nil {
		log.Printf("delivery: save %s: %v", id, err)
		return
	}
	if err := s.store.SaveBaseline(Baseline{DeliveryID: rec.DeliveryID, Seq: rec.Seq, AppliedAt: now}); err != nil {
		log.Printf("delivery: save baseline: %v", err)
	}
}

func executionIndex(rec *Record, execID string) int {
	for i, exec := range rec.Executions {
		if exec.ID == execID {
			return i
		}
	}
	return -1
}

// seedRuns 把已记录的成功部署步骤对应的编排运行读回来（调用方持有 s.mu）。
// 续跑时后续的部署后验证按真实运行结果判定，而不是凭空认定或直接判失败。
func (s *Service) seedRuns(runs map[string]*orchestrator.Run, rec *Record, steps []Step) {
	byName := map[string]Step{}
	for _, step := range steps {
		if step.Check == "deploy" {
			byName[step.Name] = step
		}
	}
	for _, exec := range rec.Executions {
		for _, step := range exec.Steps {
			if !step.OK {
				continue
			}
			runID, _ := step.DetailParams["run_id"].(string)
			if runID == "" {
				continue
			}
			plan, ok := byName[step.Name]
			if !ok {
				continue
			}
			run, err := s.engine.GetRun(runID)
			if err != nil {
				continue
			}
			runs[plan.Project] = run
		}
	}
}

// runStep 执行一步并返回记录（失败如实返回，不降级）。planDigest 供站点
// 退役步骤携带审批证据（插件要求 retirement.plan_digest）。
func (s *Service) runStep(ctx context.Context, step Step, stepID, planDigest string, runs map[string]*orchestrator.Run) ExecutionStep {
	result := ExecutionStep{ID: stepID, Name: step.Name}

	// 站点步骤走站点执行器（插件 + 本地发布目录），不走服务部署引擎。
	if step.Site != nil {
		return s.runSiteStep(ctx, step, stepID, planDigest)
	}

	switch step.Check {
	case "deploy":
		run, err := s.engine.DeployTarget(ctx, step.Project, step.Version)
		if err != nil {
			result.Detail = fmt.Sprintf("deploy %s -> %s failed: %v", step.Project, step.Version, err)
			result.DetailCode = "delivery_step_deploy_failed"
			return result
		}
		runs[step.Project] = run
		if run.State != "done" {
			result.Detail = fmt.Sprintf("orchestration run %s finished %s for project %s: %s",
				run.ID, run.State, step.Project, projectDetail(run, step.Project))
			result.DetailCode = "delivery_step_deploy_failed"
			result.DetailParams = map[string]any{"run_id": run.ID}
			return result
		}
		result.OK = true
		result.Detail = fmt.Sprintf("orchestration run %s: %s", run.ID, projectDetail(run, step.Project))
		result.DetailCode = "delivery_step_deployed"
		result.DetailParams = map[string]any{"run_id": run.ID}
		return result

	case "deploy-verify":
		run := runs[step.Project]
		if run == nil {
			result.Detail = "no deployment run recorded for project " + step.Project
			result.DetailCode = "delivery_step_verify_missing"
			return result
		}
		res, ok := run.Results[step.Project]
		if !ok || res == nil {
			result.Detail = "deployment run " + run.ID + " has no result for project " + step.Project
			result.DetailCode = "delivery_step_verify_missing"
			return result
		}
		for _, pipeline := range res.Steps {
			if !pipeline.OK {
				result.Detail = fmt.Sprintf("pipeline step %s failed after the switch: %s", pipeline.Name, pipeline.Detail)
				result.DetailCode = "delivery_step_verify_failed"
				return result
			}
		}
		result.OK = true
		result.Detail = fmt.Sprintf("health and smoke verification passed (%d pipeline step(s))", len(res.Steps))
		result.DetailCode = "delivery_step_verified"
		return result

	case "retire":
		outcome, err := s.engine.RetirePanelProject(ctx, step.Project)
		if err != nil {
			result.Detail = fmt.Sprintf("retire %s failed: %v", step.Project, err)
			result.DetailCode = "delivery_step_retire_failed"
			return result
		}
		result.OK = true
		result.Detail = fmt.Sprintf("panel project retired via the explicit retire action: %s", outcome)
		result.DetailCode = "delivery_step_retired"
		return result

	case "data", "topology":
		// 计划里的数据清理与拓扑变更是阻断项，正常不会走到这里；
		// 真走到这里也必须拒绝，绝不假装成功。
		result.Detail = fmt.Sprintf("the adapter cannot execute a %q step; an operator must perform it: %s", step.Action, step.Detail)
		result.DetailCode = "delivery_step_unsupported"
		return result

	default:
		// 只读核对步骤（read/verify）：其结论就是本次应用前重新推导计划时
		// 复核的结果（同一份步骤、同一份摘要），如实记入执行记录。
		result.OK = true
		result.Detail = step.Detail
		result.DetailCode = step.DetailCode
		result.DetailParams = step.DetailParams
		return result
	}
}

// succeededStep 返回已成功执行过该步骤的执行记录 ID（无则空）。
func succeededStep(rec *Record, stepID string) string {
	for _, exec := range rec.Executions {
		for _, step := range exec.Steps {
			if step.ID == stepID && step.OK {
				return exec.ID
			}
		}
	}
	return ""
}

// projectDetail 把一次编排运行里该项目的结论压成一行。
func projectDetail(run *orchestrator.Run, project string) string {
	res, ok := run.Results[project]
	if !ok || res == nil {
		return "no project result"
	}
	var steps []string
	for _, step := range res.Steps {
		state := "ok"
		if !step.OK {
			state = "failed"
		}
		steps = append(steps, step.Name+"="+state)
	}
	detail := fmt.Sprintf("outcome %s", res.Outcome)
	if res.Detail != "" {
		detail += " (" + res.Detail + ")"
	}
	if len(steps) > 0 {
		detail += "; pipeline " + strings.Join(steps, ", ")
	}
	return detail
}
