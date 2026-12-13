package orchestrator

import (
	"os"
	"path/filepath"
	"testing"

	"HA-Cupbearer/internal/manifest"
)

func TestSameRealPath(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "releases", "v1", "hasd")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current", "hasd")
	if err := os.Symlink(filepath.Join(dir, "releases", "v1"), filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	if !sameRealPath(real, link) {
		t.Fatal("symlinked current should match the release binary")
	}
	other := filepath.Join(dir, "releases", "other")
	if err := os.WriteFile(other, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if sameRealPath(real, other) {
		t.Fatal("different binaries must not match")
	}
	if sameRealPath(real, filepath.Join(dir, "missing")) {
		t.Fatal("missing path must not match")
	}
}

func TestIsSelfProject(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve test executable")
	}
	bin := filepath.Base(exe)
	m := &manifest.Manifest{Project: "ha-cupbearer"}
	m.Baremetal.Install.BinaryName = bin
	o := &Orchestrator{}

	// 在位可执行文件就在 <root>/current/<binary> 下：判定为自身。
	if err := os.MkdirAll(filepath.Join(dir, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "current", bin)); err != nil {
		t.Skip("cannot symlink test executable:", err)
	}
	eff := effective{runtime: "baremetal", root: dir, manager: "tinyvisor", layout: LayoutLegacyReleasesCurrent}
	if !o.isSelfProject(m, eff) {
		t.Fatal("expected self-project match")
	}

	// 扁平布局：在位可执行文件在 <root>/<binary> 同样判定为自身。
	flatDir := filepath.Join(dir, "flat")
	if err := os.MkdirAll(flatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(flatDir, bin)); err != nil {
		t.Skip("cannot symlink test executable:", err)
	}
	if !o.isSelfProject(m, effective{runtime: "baremetal", root: flatDir, manager: "tinyvisor", layout: LayoutFlatRuntimeDir}) {
		t.Fatal("expected self-project match on flat layout")
	}

	// 容器形态 / 别的安装根 / 别的二进制名都不能误判为自身。
	if o.isSelfProject(m, effective{runtime: "container", root: dir, manager: "tinyvisor", layout: LayoutLegacyReleasesCurrent}) {
		t.Fatal("container runtime must not be self")
	}
	if o.isSelfProject(m, effective{runtime: "baremetal", root: filepath.Join(dir, "elsewhere"), manager: "tinyvisor", layout: LayoutLegacyReleasesCurrent}) {
		t.Fatal("different root must not be self")
	}
	other := &manifest.Manifest{Project: "other"}
	other.Baremetal.Install.BinaryName = "other-bin"
	if o.isSelfProject(other, eff) {
		t.Fatal("different binary must not be self")
	}
}
