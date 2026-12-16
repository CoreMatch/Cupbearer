// Package delivery 是 Cupbearer 部署侧的交付版本（交付记录）实现：
// 从 Grail 上游发现签名交付记录、按本地策略决定处置、推导确定性计划、
// 经人工批准后执行，并在四个契约端点上如实呈现本地状态。
//
// 纪律：
//   - 验签先于接受：信封必须用凭据文件里钉住的根公钥验过才落盘；
//   - 不丢交付：游标只在整批记录落盘后推进，重启后能重新发现未处理项；
//   - 计划确定且可摘要：同一输入产出同一计划与同一 plan_digest；
//   - 绝不半途：计划里有适配器表达不了的步骤时，应用整份拒绝；
//   - 执行幂等：每个变更步骤有稳定执行 ID，已成功的步骤永不重放。
package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"HA-Cupbearer/internal/distribution/model"
)

// State 是交付记录的本地处置状态（契约 ha-cupbearer.yaml 1.18.0 枚举）。
type State string

const (
	StateDiscovered      State = "discovered"
	StateRegistered      State = "registered"
	StatePendingApproval State = "pending-approval"
	StateApproved        State = "approved"
	StateApplying        State = "applying"
	StateApplied         State = "applied"
	StateFailed          State = "failed"
	StateRejected        State = "rejected"
)

// 策略处置的稳定机器令牌（契约 policy_decision）。
const (
	DecisionApply        = "apply"
	DecisionWait         = "wait"
	DecisionRegisterOnly = "register-only"
	DecisionReject       = "reject"
)

// 规则里可写的处置（配置侧用描述性名字，落库后归一为上面的令牌）。
const (
	RuleAutoApply              = "auto-apply"
	RulePreviewPendingApproval = "preview-pending-approval"
	RuleRegisterOnly           = "register-only"
)

// Record 是一条交付记录在本实例的本地状态。
type Record struct {
	DeliveryID   string    `json:"delivery_id"`
	Seq          int64     `json:"seq"`
	Issuer       string    `json:"issuer,omitempty"`
	IssuedAt     string    `json:"issued_at,omitempty"`
	Environment  string    `json:"environment,omitempty"`
	DiscoveredAt time.Time `json:"discovered_at"`
	// Digest 是签名负载字节的 sha256（验签通过的那份字节，不是重新序列化的结果）。
	Digest     string                 `json:"digest,omitempty"`
	Manifest   model.DeliveryManifest `json:"manifest"`
	State      State                  `json:"state"`
	Policy     Policy                 `json:"policy"`
	Plan       *Plan                  `json:"plan,omitempty"`
	Approval   Approval               `json:"approval"`
	Executions []Execution            `json:"executions,omitempty"`
	Notes      []string               `json:"notes,omitempty"`
	// RequiresHumanApproval 在现实漂移撤销批准后置位：此后策略不再自动批准，
	// 必须由人工批准新计划（批准只对一份计划有效）。
	RequiresHumanApproval bool `json:"requires_human_approval,omitempty"`
}

// Policy 是一条交付的本地策略结论。
type Policy struct {
	Decision            string         `json:"decision"`
	MatchedRule         string         `json:"matched_rule,omitempty"`
	PendingReason       string         `json:"pending_reason,omitempty"`
	PendingReasonCode   string         `json:"pending_reason_code,omitempty"`
	PendingReasonParams map[string]any `json:"pending_reason_params,omitempty"`
}

// setPending 记录"为什么现在不可执行"的原文与结构化伴生。
func (p *Policy) setPending(text, code string, params map[string]any) {
	p.PendingReason = text
	p.PendingReasonCode = code
	p.PendingReasonParams = params
}

// clearPending 清空待办原因（交付已可执行）。
func (p *Policy) clearPending() {
	p.PendingReason = ""
	p.PendingReasonCode = ""
	p.PendingReasonParams = nil
}

// Plan 是为一条交付推导出的执行计划。
type Plan struct {
	PlanDigest    string    `json:"plan_digest"`
	Baseline      string    `json:"baseline"`
	PolicyVersion string    `json:"policy_version"`
	CreatedAt     time.Time `json:"created_at"`
	Steps         []Step    `json:"steps"`
	// Blockers 是适配器表达不了或前置条件不成立的条目（内部字段：
	// 应用据此整份拒绝；对外通过 pending_reason 与步骤 detail 呈现）。
	Blockers []string `json:"blockers,omitempty"`
	// DeliveryDigest 记录计划所依据的交付字节摘要（内部字段）。
	DeliveryDigest string `json:"delivery_digest,omitempty"`
}

// Step 是计划里的一个有序步骤。
type Step struct {
	Name           string         `json:"name"`
	Action         string         `json:"action"`
	Target         string         `json:"target,omitempty"`
	Detail         string         `json:"detail,omitempty"`
	DetailCode     string         `json:"detail_code,omitempty"`
	DetailParams   map[string]any `json:"detail_params,omitempty"`
	Rollbackable   bool           `json:"rollbackable"`
	Downtime       bool           `json:"downtime"`
	Data           bool           `json:"data"`
	ManualRecovery bool           `json:"manual_recovery"`
	// 以下为内部执行字段（参与摘要计算，不随契约视图下发）。
	Project string `json:"project,omitempty"`
	Version string `json:"version,omitempty"`
	Check   string `json:"check,omitempty"`
	// Site 非空表示这是静态站点步骤（Check 形如 "site:<op>"）。站点步骤
	// 由 site_apply.go 执行，不走服务部署引擎；参数参与计划摘要。
	Site *SiteStepSpec `json:"site,omitempty"`
}

// Approval 是当前计划的批准状态。
type Approval struct {
	Required   bool       `json:"required"`
	Approved   bool       `json:"approved"`
	PlanDigest string     `json:"plan_digest,omitempty"`
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
	ApprovedBy string     `json:"approved_by,omitempty"`
}

// Execution 是一次计划执行尝试。
type Execution struct {
	ID         string          `json:"id"`
	PlanDigest string          `json:"plan_digest"`
	State      string          `json:"state"` // running | done | failed
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	Steps      []ExecutionStep `json:"steps,omitempty"`
	Notes      []string        `json:"notes,omitempty"`
}

// ExecutionStep 是执行记录里的一步。
type ExecutionStep struct {
	// ID 是稳定执行 ID：同一计划同一位置同一步骤恒等，已成功的步骤永不重放。
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	OK           bool           `json:"ok"`
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// Baseline 是"最近一次成功应用的交付"（计划推导的基线证据）。
type Baseline struct {
	DeliveryID string    `json:"delivery_id"`
	Seq        int64     `json:"seq"`
	AppliedAt  time.Time `json:"applied_at"`
}

// label 返回基线的稳定标识（进入计划摘要）。
func (b Baseline) label() string {
	if b.DeliveryID == "" {
		return "none"
	}
	return fmt.Sprintf("delivery:%s@seq%d", b.DeliveryID, b.Seq)
}

// digestInput 是计划摘要的规范化输入：交付字节、基线、策略版本与有序步骤。
// 不含 created_at（时间不是计划的输入）。
type digestInput struct {
	DeliveryDigest string `json:"delivery_digest"`
	Baseline       string `json:"baseline"`
	PolicyVersion  string `json:"policy_version"`
	Steps          []Step `json:"steps"`
}

// computePlanDigest 计算计划摘要（sha256:<64hex>）。步骤按计划顺序参与，
// 任何输入变化（交付重发、基线变化、策略变化、实际状态漂移）都会改变摘要。
func computePlanDigest(deliveryDigest, baseline, policyVersion string, steps []Step) (string, error) {
	raw, err := json.Marshal(digestInput{
		DeliveryDigest: deliveryDigest,
		Baseline:       baseline,
		PolicyVersion:  policyVersion,
		Steps:          steps,
	})
	if err != nil {
		return "", fmt.Errorf("marshal plan digest input: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// payloadDigest 计算签名负载字节的摘要。
func payloadDigest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// stepExecutionID 为计划里的一步生成稳定执行 ID。
func stepExecutionID(planDigest string, index int, step Step) string {
	raw := fmt.Sprintf("%s|%d|%s|%s|%s", planDigest, index, step.Name, step.Action, step.Target)
	sum := sha256.Sum256([]byte(raw))
	return "exec-" + hex.EncodeToString(sum[:8])
}

// --- 契约视图（ha-cupbearer.yaml 1.18.0，字段名不得改动） ---

// Summary 是契约 DeployDeliverySummary。
type Summary struct {
	DeliveryID          string         `json:"delivery_id"`
	Seq                 int64          `json:"seq"`
	Environment         string         `json:"environment,omitempty"`
	IssuedAt            string         `json:"issued_at,omitempty"`
	DiscoveredAt        time.Time      `json:"discovered_at"`
	State               State          `json:"state"`
	PolicyDecision      string         `json:"policy_decision,omitempty"`
	MatchedRule         string         `json:"matched_rule,omitempty"`
	PendingReason       string         `json:"pending_reason,omitempty"`
	PendingReasonCode   string         `json:"pending_reason_code,omitempty"`
	PendingReasonParams map[string]any `json:"pending_reason_params,omitempty"`
}

// Detail 是契约 DeployDeliveryDetail。
type Detail struct {
	Summary
	Services   []string        `json:"services,omitempty"`
	Artifacts  []ArtifactView  `json:"artifacts,omitempty"`
	Plan       *PlanView       `json:"plan,omitempty"`
	Approval   Approval        `json:"approval"`
	Executions []ExecutionView `json:"executions,omitempty"`
}

// ArtifactView 是契约 DeployDeliveryArtifact：交付在册产物的一条对外视图
// （契约 1.19.0 baremetal.artifacts[]）。Unit 空串表示该服务的主单元；
// 只填已核实的事实——清单里带的（版本/渠道/平台/摘要/大小/交付号）与本地清单
// 能解析出的（单元标识、运行时目录、可执行文件路径）。
type ArtifactView struct {
	Service    string `json:"service"`
	Unit       string `json:"unit"`
	Version    string `json:"version"`
	Source     string `json:"source,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Digest     string `json:"digest,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	RuntimeDir string `json:"runtime_dir,omitempty"`
	BinaryPath string `json:"binary_path,omitempty"`
	Channel    string `json:"channel,omitempty"`
	DeliveryID string `json:"delivery_id,omitempty"`
}

// PlanView 是契约 DeployDeliveryPlan。
type PlanView struct {
	PlanDigest    string     `json:"plan_digest"`
	Baseline      string     `json:"baseline"`
	PolicyVersion string     `json:"policy_version"`
	CreatedAt     time.Time  `json:"created_at"`
	Steps         []StepView `json:"steps"`
}

// StepView 是契约 DeployPlanStep。
type StepView struct {
	Name           string         `json:"name"`
	Action         string         `json:"action"`
	Target         string         `json:"target,omitempty"`
	Detail         string         `json:"detail,omitempty"`
	DetailCode     string         `json:"detail_code,omitempty"`
	DetailParams   map[string]any `json:"detail_params,omitempty"`
	Rollbackable   bool           `json:"rollbackable"`
	Downtime       bool           `json:"downtime"`
	Data           bool           `json:"data"`
	ManualRecovery bool           `json:"manual_recovery"`
}

// ExecutionView 是契约 DeployExecutionRecord。
type ExecutionView struct {
	ID         string              `json:"id"`
	PlanDigest string              `json:"plan_digest,omitempty"`
	State      string              `json:"state"`
	StartedAt  time.Time           `json:"started_at"`
	FinishedAt *time.Time          `json:"finished_at,omitempty"`
	Steps      []ExecutionStepView `json:"steps,omitempty"`
	Notes      []string            `json:"notes,omitempty"`
}

// ExecutionStepView 是契约 OrchestrationStepRecord。
type ExecutionStepView struct {
	Name         string         `json:"name"`
	OK           bool           `json:"ok"`
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// SummaryOf 返回记录的列表视图。
func (r *Record) SummaryOf() Summary {
	return Summary{
		DeliveryID:          r.DeliveryID,
		Seq:                 r.Seq,
		Environment:         r.Environment,
		IssuedAt:            r.IssuedAt,
		DiscoveredAt:        r.DiscoveredAt,
		State:               r.State,
		PolicyDecision:      r.Policy.Decision,
		MatchedRule:         r.Policy.MatchedRule,
		PendingReason:       r.Policy.PendingReason,
		PendingReasonCode:   r.Policy.PendingReasonCode,
		PendingReasonParams: r.Policy.PendingReasonParams,
	}
}

// DetailOf 返回记录的详情视图。
func (r *Record) DetailOf() Detail {
	detail := Detail{Summary: r.SummaryOf(), Approval: r.Approval}
	for _, svc := range r.Manifest.Services {
		detail.Services = append(detail.Services, svc.ServiceID)
		refs := svc.ArtifactRefs()
		if len(refs) < 2 {
			// 单产物服务不新增 artifacts 键：详情响应与 1.19.0 之前逐字节一致。
			continue
		}
		for _, ref := range refs {
			detail.Artifacts = append(detail.Artifacts, ArtifactView{
				Service:    svc.ServiceID,
				Version:    ref.Version,
				Source:     "grail", // 交付字节一律经 Grail 渠道钉住
				Platform:   ref.Platform,
				Digest:     ref.Digest,
				SizeBytes:  ref.Size,
				Channel:    ref.Channel,
				DeliveryID: r.DeliveryID,
			})
		}
	}
	if r.Plan != nil {
		detail.Plan = planView(r.Plan)
	}
	for _, exec := range r.Executions {
		detail.Executions = append(detail.Executions, executionView(exec))
	}
	return detail
}

func planView(p *Plan) *PlanView {
	view := &PlanView{
		PlanDigest:    p.PlanDigest,
		Baseline:      p.Baseline,
		PolicyVersion: p.PolicyVersion,
		CreatedAt:     p.CreatedAt,
		Steps:         make([]StepView, 0, len(p.Steps)),
	}
	for _, step := range p.Steps {
		view.Steps = append(view.Steps, StepView{
			Name:           step.Name,
			Action:         step.Action,
			Target:         step.Target,
			Detail:         step.Detail,
			DetailCode:     step.DetailCode,
			DetailParams:   step.DetailParams,
			Rollbackable:   step.Rollbackable,
			Downtime:       step.Downtime,
			Data:           step.Data,
			ManualRecovery: step.ManualRecovery,
		})
	}
	return view
}

// ExecutionViewOf 返回一次执行记录的契约视图。
func ExecutionViewOf(exec Execution) ExecutionView { return executionView(exec) }

func executionView(exec Execution) ExecutionView {
	view := ExecutionView{
		ID:         exec.ID,
		PlanDigest: exec.PlanDigest,
		State:      exec.State,
		StartedAt:  exec.StartedAt,
		FinishedAt: exec.FinishedAt,
		Notes:      exec.Notes,
	}
	for _, step := range exec.Steps {
		view.Steps = append(view.Steps, ExecutionStepView{
			Name:         step.Name,
			OK:           step.OK,
			Detail:       step.Detail,
			DetailCode:   step.DetailCode,
			DetailParams: step.DetailParams,
		})
	}
	return view
}
