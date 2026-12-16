package delivery

// 站点处置策略（ha-cupbearer.yaml §站点策略）：按声明顺序匹配 site_rules，
// 首条命中者决定处置；无命中即阻断（fail-closed）。站点是公网入口，
// 未声明的站点变更一律不执行——这与服务规则"无命中 register-only"不同。

import (
	"fmt"

	"HA-Cupbearer/internal/models"
)

// sitePolicy 是配置声明的站点规则集（构造时校验）。
type sitePolicy struct {
	rules []models.SiteRule
}

// sitePolicyInput 是匹配一个站点所需的交付事实。
type sitePolicyInput struct {
	Environment   string
	Issuer        string
	ServiceID     string
	Manager       string
	Server        string
	Intent        string
	ContentSource string
}

func newSitePolicy(rules []models.SiteRule) (*sitePolicy, error) {
	p := &sitePolicy{rules: append([]models.SiteRule(nil), rules...)}
	for i, rule := range p.rules {
		if rule.Name == "" {
			return nil, fmt.Errorf("delivery site rule %d: name is required", i)
		}
		switch rule.Decision {
		case RuleAutoApply, RulePreviewPendingApproval, RuleRegisterOnly:
		default:
			return nil, fmt.Errorf("delivery site rule %d (%q): unknown decision %q (want %s | %s | %s)",
				i, rule.Name, rule.Decision, RuleAutoApply, RulePreviewPendingApproval, RuleRegisterOnly)
		}
	}
	return p, nil
}

// decide 返回站点的处置、命中规则名与是否放行。无命中即阻断。
func (p *sitePolicy) decide(in sitePolicyInput) (decision, ruleName string, allowed bool) {
	for _, rule := range p.rules {
		if !siteRuleMatches(rule, in) {
			continue
		}
		switch rule.Decision {
		case RuleAutoApply:
			return DecisionApply, rule.Name, true
		case RulePreviewPendingApproval:
			return DecisionWait, rule.Name, true
		case RuleRegisterOnly:
			return DecisionRegisterOnly, rule.Name, true
		}
	}
	return "", "", false
}

func siteRuleMatches(rule models.SiteRule, in sitePolicyInput) bool {
	if rule.Environment != "" && rule.Environment != in.Environment {
		return false
	}
	if rule.Issuer != "" && rule.Issuer != in.Issuer {
		return false
	}
	if rule.ServiceID != "" && rule.ServiceID != in.ServiceID {
		return false
	}
	if rule.Manager != "" && rule.Manager != in.Manager {
		return false
	}
	if rule.Server != "" && rule.Server != in.Server {
		return false
	}
	if rule.Intent != "" && rule.Intent != in.Intent {
		return false
	}
	if rule.ContentSource != "" && rule.ContentSource != in.ContentSource {
		return false
	}
	return true
}
