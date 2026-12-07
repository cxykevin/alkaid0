package startup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureIgnoreFileCreates(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "gitignore")

	if err := ensureIgnoreFile(path); err != nil {
		t.Fatalf("ensureIgnoreFile error: %v", err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected file to exist: %v", err)
	}
}

func TestAppendIgnoreIfMissing(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "gitignore")

	if err := os.WriteFile(path, []byte("node_modules\n"), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	if err := appendIgnoreIfMissing(path); err != nil {
		t.Fatalf("appendIgnoreIfMissing error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file error: %v", err)
	}
	content := string(data)
	for _, entry := range []string{".alkaid0/", ".alk_*", "*.alkmount"} {
		if !strings.Contains(content, entry) {
			t.Fatalf("expected %q entry, got: %q", entry, content)
		}
	}

	if err := appendIgnoreIfMissing(path); err != nil {
		t.Fatalf("appendIgnoreIfMissing second call error: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file error: %v", err)
	}
	content = string(data)
	if got := strings.Count(content, ".alkaid0/"); got != 1 {
		t.Fatalf("expected single .alkaid0/ entry, got %d: %q", got, content)
	}
	if got := strings.Count(content, "*.alkmount"); got != 1 {
		t.Fatalf("expected single *.alkmount entry, got %d: %q", got, content)
	}
}

// 升级场景：全局 gitignore 里已有旧的两条，追加时只补 *.alkmount，不重复旧条目。
func TestAppendIgnoreIfMissing_AddsAlkMountToExistingBlock(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "gitignore")

	old := "# alkaid0\n.alkaid0/\n.alk_*\n"
	if err := os.WriteFile(path, []byte(old), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	if err := appendIgnoreIfMissing(path); err != nil {
		t.Fatalf("appendIgnoreIfMissing error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file error: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "*.alkmount") {
		t.Fatalf("expected *.alkmount entry, got: %q", content)
	}
	if got := strings.Count(content, ".alkaid0/"); got != 1 {
		t.Fatalf("expected single .alkaid0/ entry after upgrade, got %d: %q", got, content)
	}
	if got := strings.Count(content, ".alk_*"); got != 1 {
		t.Fatalf("expected single .alk_* entry after upgrade, got %d: %q", got, content)
	}
}

func TestGetGitGlobalExcludePath_DefaultPathWhenExists(t *testing.T) {
	tempDir := t.TempDir()
	xdgDir := filepath.Join(tempDir, "xdg")
	ignorePath := filepath.Join(xdgDir, "git", "ignore")

	if err := os.MkdirAll(filepath.Dir(ignorePath), 0755); err != nil {
		t.Fatalf("mkdir error: %v", err)
	}
	if err := os.WriteFile(ignorePath, []byte(""), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("PATH", "")

	path, fromConfig, err := getGitGlobalExcludePath()
	if err != nil {
		t.Fatalf("getGitGlobalExcludePath error: %v", err)
	}
	if fromConfig {
		t.Fatalf("expected fromConfig=false")
	}
	if path != ignorePath {
		t.Fatalf("expected path %q, got %q", ignorePath, path)
	}
}

func TestGetGitGlobalExcludePath_FallbackToHomeGitignore(t *testing.T) {
	tempDir := t.TempDir()
	homeDir := filepath.Join(tempDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("mkdir error: %v", err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PATH", "")

	path, fromConfig, err := getGitGlobalExcludePath()
	if err != nil {
		t.Fatalf("getGitGlobalExcludePath error: %v", err)
	}
	if fromConfig {
		t.Fatalf("expected fromConfig=false")
	}
	if path != "~/.gitignore" {
		t.Fatalf("expected path to be ~/.gitignore, got %q", path)
	}
}

func TestGitInitMarkerPath_UsesConfigDir(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	markerPath, err := gitInitMarkerPathFor(configPath)
	if err != nil {
		t.Fatalf("gitInitMarkerPathFor error: %v", err)
	}
	if markerPath != filepath.Join(tempDir, "git-inited.txt") {
		t.Fatalf("unexpected marker path: %q", markerPath)
	}
}

// 已初始化（marker 存在）时仍要幂等补齐新增的默认条目，只是不再改 git 全局配置。
func TestEnsureGlobalGitIgnore_BackfillsMissingEntriesWhenMarkerExists(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	markerPath := filepath.Join(tempDir, "git-inited.txt")
	xdgDir := filepath.Join(tempDir, "xdg")
	ignorePath := filepath.Join(xdgDir, "git", "ignore")

	if err := os.MkdirAll(filepath.Dir(ignorePath), 0755); err != nil {
		t.Fatalf("mkdir xdg error: %v", err)
	}
	if err := os.WriteFile(markerPath, []byte(""), 0644); err != nil {
		t.Fatalf("write marker error: %v", err)
	}
	// 模拟老版本已经写入的块（缺 *.alkmount）。
	if err := os.WriteFile(ignorePath, []byte("# alkaid0\n.alkaid0/\n.alk_*\n"), 0644); err != nil {
		t.Fatalf("write gitignore error: %v", err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	// 空 PATH 让 readGitConfigValue 找不到 git，走默认路径，避免污染真实全局配置。
	t.Setenv("PATH", "")

	ensureGlobalGitIgnoreFor(configPath)

	data, err := os.ReadFile(ignorePath)
	if err != nil {
		t.Fatalf("read gitignore error: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "*.alkmount") {
		t.Fatalf("expected *.alkmount to be backfilled, got: %q", content)
	}
	if got := strings.Count(content, ".alkaid0/"); got != 1 {
		t.Fatalf("expected single .alkaid0/ entry, got %d: %q", got, content)
	}
}
