package docker

import (
	"errors"
	"strings"
	"testing"
)

// ClassifyPullError 必须把不同种类的 registry 拒绝映射成可读的、
// 互不混淆的原因（401/403/404/429 各是各的问题）。
func TestClassifyPullError(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"unauthorized", `docker pull limeight/ha-x: exit status 1: unauthorized: authentication required`, "认证失败（401）"},
		{"denied", `docker pull limeight/ha-x: exit status 1: pull access denied for limeight/ha-x`, "没有权限拉取"},
		{"forbidden", `requested access to the resource is denied`, "没有权限拉取"},
		{"manifest unknown", `manifest unknown`, "不存在"},
		{"not found", `Error response from daemon: repository limeight/ha-x not found: does not exist`, "不存在"},
		{"rate limit", `toomanyrequests: You have reached your pull rate limit`, "限流（429）"},
		{"other", `connection reset by peer`, "拉取"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ClassifyPullError("limeight/ha-x", errors.New(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("classify(%q) = %v, want contain %q", tc.raw, err, tc.want)
			}
			// 原始错误必须保留（%w 链），不许吞掉细节。
			if !strings.Contains(err.Error(), tc.raw) {
				t.Fatalf("classified error must keep the raw detail: %v", err)
			}
		})
	}
	if ClassifyPullError("x", nil) != nil {
		t.Fatal("nil error must classify to nil")
	}
}

// i18n 伴生：分类错误必须以 UserError 携带 docker_pull_* 字典键与参数，
// 文本与原输出逐字一致，且保留底层错误链。
func TestClassifyPullErrorCarriesStructuredCode(t *testing.T) {
	cases := []struct {
		raw  string
		code string
	}{
		{`unauthorized: authentication required`, "docker_pull_unauthorized"},
		{`pull access denied for limeight/ha-x`, "docker_pull_forbidden"},
		{`manifest unknown`, "docker_pull_not_found"},
		{`toomanyrequests: rate limit`, "docker_pull_rate_limited"},
		{`connection reset by peer`, "docker_pull_failed"},
	}
	for _, tc := range cases {
		cause := errors.New(tc.raw)
		err := ClassifyPullError("limeight/ha-x", cause)
		ue := AsUserError(err)
		if ue == nil {
			t.Fatalf("classified error must be a *UserError: %T", err)
		}
		if ue.Message.Code != tc.code {
			t.Errorf("classify(%q) code = %q, want %q", tc.raw, ue.Message.Code, tc.code)
		}
		if ue.Message.Params["ref"] != "limeight/ha-x" || ue.Message.Params["cause"] != tc.raw {
			t.Errorf("classify(%q) params = %v, want ref+cause", tc.raw, ue.Message.Params)
		}
		if ue.Message.Text != err.Error() {
			t.Errorf("message text must equal Error(): %q != %q", ue.Message.Text, err.Error())
		}
		if !errors.Is(err, cause) {
			t.Errorf("error chain must keep the cause: %v", err)
		}
	}
}
