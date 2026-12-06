package orchestrator

// 全局发布通道的回归测试：resolveManifest 的部署时内存覆盖（仅 grail 来源、
// 绝不回写原清单）、SetReleaseChannel 的词表校验与 settings.json 持久化。

import (
	"testing"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

func channelTestManifest(source, channel string) *manifest.Manifest {
	return &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "service",
		Project:         "svc-a",
		Baremetal: manifest.Baremetal{
			Artifact: manifest.ArtifactSpec{
				Source: source,
				Grail: manifest.GrailSpec{
					BaseURL: "https://grail.example.internal",
					Project: "svc-a",
					Channel: channel,
				},
			},
		},
	}
}

func TestResolveManifestGlobalChannelOverride(t *testing.T) {
	o := &Orchestrator{cfg: &models.Config{}}

	// 未设置（default）：沿用清单声明的渠道。
	if got := o.resolveManifest(channelTestManifest("grail", "ci")).Baremetal.Artifact.Grail.Channel; got != "ci" {
		t.Fatalf("channel = %q, want ci (no override when unset)", got)
	}

	// 显式渠道：统一覆盖 grail 项目，且只改内存副本。
	o.releaseChannel = "release"
	m := channelTestManifest("grail", "ci")
	if got := o.resolveManifest(m).Baremetal.Artifact.Grail.Channel; got != "release" {
		t.Fatalf("channel = %q, want release (global override)", got)
	}
	if m.Baremetal.Artifact.Grail.Channel != "ci" {
		t.Fatal("global override mutated the source manifest")
	}

	// 改回不覆盖：恢复清单声明值。
	o.releaseChannel = ""
	if got := o.resolveManifest(channelTestManifest("grail", "candidate")).Baremetal.Artifact.Grail.Channel; got != "candidate" {
		t.Fatalf("channel = %q, want candidate after reset to default", got)
	}

	// 非 grail 来源不受影响。
	o.releaseChannel = "release"
	local := channelTestManifest("local_path", "ci")
	local.Baremetal.Artifact.LocalPath = "/tmp/svc-a"
	if got := o.resolveManifest(local).Baremetal.Artifact.Grail.Channel; got != "ci" {
		t.Fatalf("non-grail project channel overwritten: %q", got)
	}
}

func TestSetReleaseChannelValidationAndPersistence(t *testing.T) {
	cfg := &models.Config{}
	cfg.Orchestration.StateDir = t.TempDir()
	o := New(cfg, &config.Credentials{})

	if got := o.ReleaseChannel(); got != "default" {
		t.Fatalf("initial channel = %q, want default", got)
	}

	// 非法值：报错且不改值。
	if err := o.SetReleaseChannel("beta"); err == nil {
		t.Fatal("SetReleaseChannel(beta) want error, got nil")
	}
	if got := o.ReleaseChannel(); got != "default" {
		t.Fatalf("channel = %q after rejected set, want default", got)
	}

	// 显式渠道：内存生效并落盘，新实例重启后保持。
	if err := o.SetReleaseChannel("candidate"); err != nil {
		t.Fatal(err)
	}
	if got := o.ReleaseChannel(); got != "candidate" {
		t.Fatalf("channel = %q, want candidate", got)
	}
	if got := New(cfg, &config.Credentials{}).ReleaseChannel(); got != "candidate" {
		t.Fatalf("reloaded channel = %q, want candidate (persisted)", got)
	}

	// default 归一为不覆盖并同样持久。
	if err := o.SetReleaseChannel("default"); err != nil {
		t.Fatal(err)
	}
	o2 := New(cfg, &config.Credentials{})
	if o2.releaseChannel != "" {
		t.Fatalf("reloaded internal channel = %q, want empty (no override)", o2.releaseChannel)
	}
	if got := o2.ReleaseChannel(); got != "default" {
		t.Fatalf("ReleaseChannel() = %q, want default", got)
	}

	// 覆盖对 resolve 路径生效（经 SetReleaseChannel 而非直设字段）。
	if err := o.SetReleaseChannel("ci"); err != nil {
		t.Fatal(err)
	}
	if got := o.resolveManifest(channelTestManifest("grail", "release")).Baremetal.Artifact.Grail.Channel; got != "ci" {
		t.Fatalf("channel = %q, want ci via SetReleaseChannel", got)
	}
}
