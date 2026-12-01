package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cxykevin/alkaid0/config/structs"
)

func setupOverrideBase(t *testing.T) {
	t.Helper()
	cfg := structs.BuildDefault(structs.Config{})
	cfg.Model.Models = map[int32]structs.ModelConfig{
		1: {ModelName: "one", TokenLimit: 100},
		3: {ModelName: "three", TokenLimit: 300},
	}
	cfg.Hooks.OnTaskFinish = []string{"global-hook"}
	cfg.Agent.Fetch.RewriteHeaders = map[string]map[string]string{
		"x": {"A": "1"},
	}
	restore := GlobalConfigSwap(cfg)
	t.Cleanup(restore)
}

func writeOverride(t *testing.T, dir string, body string, mode os.FileMode) string {
	t.Helper()
	overrideDir := filepath.Join(dir, ".alkaid0")
	if err := os.MkdirAll(overrideDir, 0o700); err != nil {
		t.Fatalf("mkdir override dir: %v", err)
	}
	path := filepath.Join(overrideDir, "override.json")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write override: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod override: %v", err)
	}
	return path
}

func TestForNoOverrideReturnsGlobal(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	if got := For(dir); got != GlobalConfigSafe() {
		t.Fatal("no override should return the global config pointer")
	}
}

func TestForMergeSemantics(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	writeOverride(t, dir, `{
		"Model": {"Models": {
			"1": {"TokenLimit": 200},
			"2": {"ModelName": "two"},
			"3": null
		}},
		"Agent": {"Fetch": {"RewriteHeaders": {
			"x": {"B": "2"},
			"y": {"C": "3"}
		}}},
		"Hooks": {"OnTaskFinish": ["project-hook"]}
	}`, 0o600)

	cfg := For(dir)
	if cfg == GlobalConfigSafe() {
		t.Fatal("override should produce a separate config")
	}
	if cfg.Model.Models[1].ModelName != "one" || cfg.Model.Models[1].TokenLimit != 200 {
		t.Errorf("model 1 merge = %+v", cfg.Model.Models[1])
	}
	if cfg.Model.Models[2].ModelName != "two" {
		t.Errorf("model 2 = %+v", cfg.Model.Models[2])
	}
	if _, ok := cfg.Model.Models[3]; ok {
		t.Error("model 3 should be deleted by null")
	}
	x := cfg.Agent.Fetch.RewriteHeaders["x"]
	if x["A"] != "1" || x["B"] != "2" {
		t.Errorf("nested map merge = %#v", x)
	}
	if cfg.Agent.Fetch.RewriteHeaders["y"]["C"] != "3" {
		t.Errorf("nested map add = %#v", cfg.Agent.Fetch.RewriteHeaders["y"])
	}
	if got := cfg.Hooks.OnTaskFinish; len(got) != 2 || got[0] != "global-hook" || got[1] != "project-hook" {
		t.Errorf("slice append = %#v", got)
	}

	// base must stay untouched
	if GlobalConfigSafe().Model.Models[1].TokenLimit != 100 {
		t.Error("merge mutated global config")
	}
	if _, ok := GlobalConfigSafe().Model.Models[3]; !ok {
		t.Error("merge deleted global model 3")
	}
}

func TestForCacheInvalidatesOnFileChange(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	writeOverride(t, dir, `{"Model":{"DefaultModelID":1}}`, 0o600)
	if got := For(dir).Model.DefaultModelID; got != 1 {
		t.Fatalf("first override DefaultModelID = %d", got)
	}
	writeOverride(t, dir, `{"Model":{"DefaultModelID":2}}`, 0o600)
	if got := For(dir).Model.DefaultModelID; got != 2 {
		t.Fatalf("cache not invalidated, DefaultModelID = %d", got)
	}
}

// TestForCacheDetectsSameTimestampRewrite 覆盖粗粒度时间戳文件系统上的改写：
// 内容变了但 mtime、size、mode 全都没变，仅靠 mtime+size 的签名无法发现变化。
func TestForCacheDetectsSameTimestampRewrite(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	path := writeOverride(t, dir, `{"Model":{"DefaultModelID":1}}`, 0o600)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat override: %v", err)
	}
	if got := For(dir).Model.DefaultModelID; got != 1 {
		t.Fatalf("first override DefaultModelID = %d", got)
	}

	writeOverride(t, dir, `{"Model":{"DefaultModelID":2}}`, 0o600)
	// 还原 mtime，模拟 Windows/FAT/网络挂载上「同一时间戳内改写」的情形。
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if got := For(dir).Model.DefaultModelID; got != 2 {
		t.Fatalf("cache kept stale config after same-timestamp rewrite, DefaultModelID = %d", got)
	}
}

func TestForCacheInvalidatesOnGlobalSwap(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	writeOverride(t, dir, `{"ThemeID":7}`, 0o600)
	if got := For(dir).ThemeID; got != 7 {
		t.Fatalf("ThemeID = %d", got)
	}
	next := structs.BuildDefault(structs.Config{})
	next.ThemeID = 1
	restore := GlobalConfigSwap(next)
	defer restore()
	if got := For(dir).ThemeID; got != 7 {
		t.Fatalf("after global swap ThemeID = %d, want override 7", got)
	}
	InvalidateWorkspace(dir)
	if got := For(dir).ThemeID; got != 7 {
		t.Fatalf("after invalidate ThemeID = %d, want override 7", got)
	}
}

func TestForPermissionAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses DACL checks, mode bits are not meaningful")
	}
	setupOverrideBase(t)
	dir := t.TempDir()
	path := writeOverride(t, dir, `{"ThemeID":9}`, 0o644)
	if got := For(dir).ThemeID; got == 9 {
		t.Fatal("0644 override must not be applied")
	}
	if status := OverrideStatusFor(dir); status.Error == "" {
		t.Fatal("expected permission error in override status")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	InvalidateWorkspace(dir)
	if got := For(dir).ThemeID; got != 9 {
		t.Fatalf("0600 override ThemeID = %d", got)
	}

	linkDir := t.TempDir()
	link := filepath.Join(linkDir, ".alkaid0", "override.json")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if got := For(linkDir).ThemeID; got == 9 {
		t.Fatal("symlink override must not be applied")
	}
	if status := OverrideStatusFor(linkDir); status.Error == "" {
		t.Fatal("expected symlink error in override status")
	}
}

func TestForInvalidJSONIgnored(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	writeOverride(t, dir, `{not json`, 0o600)
	cfg := For(dir)
	if cfg != GlobalConfigSafe() {
		t.Fatal("invalid JSON should fall back to global config")
	}
	status := OverrideStatusFor(dir)
	if status.Applied || status.Error == "" {
		t.Fatalf("status = %+v", status)
	}
}

func TestForNewSliceElementDefaults(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	writeOverride(t, dir, `{"Context":{"Phrase":{"Phrases":[{"Short":"hi"}]}}}`, 0o600)
	cfg := For(dir)
	if len(cfg.Context.Phrase.Phrases) != 1 {
		t.Fatalf("phrases = %#v", cfg.Context.Phrase.Phrases)
	}
	// Phrase 的其它字段应保留默认值，不应整体归零。
	raw, err := json.Marshal(cfg.Context.Phrase.Phrases[0])
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	if len(obj) < 2 {
		t.Fatalf("phrase element lost default fields: %s", raw)
	}
}
