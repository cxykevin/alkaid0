package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cxykevin/alkaid0/config/structs"
)

// TestOverrideCannotSetCloudCompanion 项目级 override 不能打开随行：
// 网络暴露面属于进程级能力，不能由任意工作区的 override.json 改写。
func TestOverrideCannotSetCloudCompanion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, overrideDataDir, overrideFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"Cloud":{"Companion":{"Enable":true,"AuthKey":"k"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	base := structs.BuildDefault(&structs.Config{})
	sig := overrideFileSignature(path)
	if !sig.exists {
		t.Fatalf("override file not detected: %s", path)
	}

	cfg, status := buildWorkspaceConfig(base, path, sig)
	if status.Error != "" {
		t.Fatalf("build workspace config: %s", status.Error)
	}
	if cfg.Cloud.Companion.Enable {
		t.Fatal("project override must not be able to enable Cloud.Companion")
	}
	if cfg.Cloud.Companion.AuthKey != "" {
		t.Fatal("project override must not be able to set Cloud.Companion.AuthKey")
	}
}
