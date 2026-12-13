package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"HA-Cupbearer/internal/models"
)

// policySet 是配置声明的处置规则集（构造时校验，匹配确定）。
type policySet struct {
	rules          []models.DeliveryRule
	trustedIssuers []string
	environments   []string
	version        string
}

// policyInput 是匹配所需的交付事实（服务级维度已归一）。
type policyInput struct {
	Environment string
	Issuer      string
	ChangeScope []string
	Services    []serviceFacts
}

// serviceFacts 是一个服务的匹配事实。
type serviceFacts struct {
	ID      string
	Channel string
	Group   string
}

// newPolicySet 构造规则集并校验；非法处置值直接报错（不静默降级）。
func newPolicySet(cfg models.DeliveryConfig) (*policySet, error) {
	p := &policySet{
		rules:          append([]models.DeliveryRule(nil), cfg.Rules...),
		trustedIssuers: trimAll(cfg.TrustedIssuers),
		environments:   trimAll(cfg.Environments),
	}
	for i, rule := range p.rules {
		switch rule.Decision {
		case RuleAutoApply, RulePreviewPendingApproval, RuleRegisterOnly:
		default:
			return nil, fmt.Errorf("delivery rule %d (%q): unknown decision %q (want %s | %s | %s)",
				i, rule.Name, rule.Decision, RuleAutoApply, RulePreviewPendingApproval, RuleRegisterOnly)
		}
		if rule.Name == "" {
			return nil, fmt.Errorf("delivery rule %d: name is required", i)
		}
	}
	p.version = p.computeVersion()
	return p, nil
}

// computeVersion 计算策略版本：规则与信任白名单的规范化摘要。
// 规则一改，策略版本即变，已批准的计划随之失效。
func (p *policySet) computeVersion() string {
	raw, err := json.Marshal(struct {
		Rules          []models.DeliveryRule `json:"rules"`
		TrustedIssuers []string              `json:"trusted_issuers"`
		Environments   []string              `json:"environments"`
	}{Rules: p.rules, TrustedIssuers: p.trustedIssuers, Environments: p.environments})
	if err != nil {
		// 结构体序列化不会失败；万一失败也不允许"空版本"蒙混过关。
		return "sha256:invalid"
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Version 返回策略版本。
func (p *policySet) Version() string { return p.version }

// trust 核对 issuer 与 environment 白名单；空白名单 = 不限制。
// 返回非空文本即必须拒绝该交付（理由原文）。
func (p *policySet) trust(issuer, environment string) string {
	if len(p.trustedIssuers) > 0 && !slices.Contains(p.trustedIssuers, issuer) {
		return fmt.Sprintf("issuer %q is not in delivery.trusted_issuers", issuer)
	}
	if len(p.environments) > 0 && !slices.Contains(p.environments, environment) {
		return fmt.Sprintf("environment %q is not in delivery.environments", environment)
	}
	return ""
}

// decide 按声明顺序匹配规则，首条命中者决定处置；无命中即 register-only。
// 匹配口径宁严勿松：服务级维度要求交付内全部服务满足，变更类要求覆盖
// 交付声明的全部 change_scope。
func (p *policySet) decide(in policyInput) (string, string) {
	for _, rule := range p.rules {
		if !ruleMatches(rule, in) {
			continue
		}
		switch rule.Decision {
		case RuleAutoApply:
			return DecisionApply, rule.Name
		case RulePreviewPendingApproval:
			return DecisionWait, rule.Name
		case RuleRegisterOnly:
			return DecisionRegisterOnly, rule.Name
		}
	}
	return DecisionRegisterOnly, ""
}

func ruleMatches(rule models.DeliveryRule, in policyInput) bool {
	if rule.Environment != "" && rule.Environment != in.Environment {
		return false
	}
	if rule.Issuer != "" && rule.Issuer != in.Issuer {
		return false
	}
	if len(rule.ChangeClass) > 0 {
		if len(in.ChangeScope) == 0 {
			// 交付没声明变更类：无法证明它在规则语义之内，不命中。
			return false
		}
		for _, class := range in.ChangeScope {
			if !slices.Contains(rule.ChangeClass, class) {
				return false
			}
		}
	}
	if rule.Channel != "" || rule.ProjectGroup != "" {
		if len(in.Services) == 0 {
			return false
		}
		for _, svc := range in.Services {
			if rule.Channel != "" && svc.Channel != rule.Channel {
				return false
			}
			if rule.ProjectGroup != "" && svc.Group != rule.ProjectGroup {
				return false
			}
		}
	}
	return true
}

func trimAll(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
