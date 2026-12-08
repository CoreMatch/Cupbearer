package webuimanager

import (
	"context"
	"testing"
)

// StatusView.Detail 保留中文原文；DetailMsg 是伴生结构化消息键
// （i18n），Text 必须与 Detail 逐字一致。
func TestStatusDetailMessageCompanionDisabled(t *testing.T) {
	m := New(Config{Enabled: false}, "http://127.0.0.1:2700", "tok")
	m.Start(context.Background())
	view := m.Status(context.Background())
	if view.Mode != "disabled" || view.Detail != "webui.enabled=false" {
		t.Fatalf("legacy fields drifted: %+v", view)
	}
	if view.DetailMsg == nil || view.DetailMsg.Code != "panel_disabled" {
		t.Fatalf("missing detail_message companion: %+v", view.DetailMsg)
	}
	if view.DetailMsg.Text != view.Detail {
		t.Fatalf("companion text %q != detail %q", view.DetailMsg.Text, view.Detail)
	}
}

// 找不到二进制时的不可用态同样带稳定消息键。
func TestStatusDetailMessageCompanionBinaryMissing(t *testing.T) {
	m := New(Config{
		Enabled:    true,
		BinaryPath: t.TempDir() + "/definitely-not-a-binary",
		Listen:     "127.0.0.1:1", // 立即拒连，不触发探测/拉起
		WorkDir:    t.TempDir(),
	}, "http://127.0.0.1:2700", "tok")
	m.Start(context.Background())
	view := m.Status(context.Background())
	if view.Mode != "unavailable" {
		t.Fatalf("mode = %s, want unavailable (%+v)", view.Mode, view)
	}
	if view.DetailMsg == nil || view.DetailMsg.Code != "panel_binary_missing" {
		t.Fatalf("missing detail_message companion: %+v", view.DetailMsg)
	}
	if view.DetailMsg.Text != view.Detail || view.Detail == "" {
		t.Fatalf("companion text %q != detail %q", view.DetailMsg.Text, view.Detail)
	}
}
