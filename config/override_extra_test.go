package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cxykevin/alkaid0/config/structs"
)

func TestForMultipleWorkspacesAreIsolated(t *testing.T) {
	setupOverrideBase(t)
	dirA := t.TempDir()
	dirB := t.TempDir()
	writeOverride(t, dirA, `{"Model":{"DefaultModelID":11}}`, 0o600)
	writeOverride(t, dirB, `{"Model":{"DefaultModelID":22}}`, 0o600)

	if got := For(dirA).Model.DefaultModelID; got != 11 {
		t.Fatalf("workspace A DefaultModelID = %d", got)
	}
	if got := For(dirB).Model.DefaultModelID; got != 22 {
		t.Fatalf("workspace B DefaultModelID = %d", got)
	}
	wantDefault := structs.BuildDefault(structs.Config{}).Model.DefaultModelID
	if got := GlobalConfigSafe().Model.DefaultModelID; got != wantDefault {
		t.Fatalf("global DefaultModelID was polluted: %d", got)
	}
}

func TestApplyOverridePatchSemantics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("0600 mode assertion is Unix-specific")
	}
	setupOverrideBase(t)
	dir := t.TempDir()

	first, _ := json.Marshal(map[string]any{
		"Hooks": map[string]any{"OnTaskFinish": []string{"a"}},
		"Agent": map[string]any{"Fetch": map[string]any{"RewriteHeaders": map[string]any{
			"x":    map[string]string{"A": "1"},
			"kill": map[string]string{"A": "x"},
		}}},
	})
	if err := ApplyOverridePatch(dir, first); err != nil {
		t.Fatalf("apply first patch: %v", err)
	}
	path := OverridePath(dir)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat override: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("override perm = %04o, want 0600", perm)
	}

	second, _ := json.Marshal(map[string]any{
		"Hooks": map[string]any{"OnTaskFinish": []string{"b"}},
		"Agent": map[string]any{"Fetch": map[string]any{"RewriteHeaders": map[string]any{
			"x":    map[string]string{"B": "2"},
			"kill": nil,
		}}},
	})
	if err := ApplyOverridePatch(dir, second); err != nil {
		t.Fatalf("apply second patch: %v", err)
	}
	raw, found, err := ReadOverride(dir)
	if err != nil || !found {
		t.Fatalf("ReadOverride: found=%v err=%v", found, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	hooks := obj["Hooks"].(map[string]any)["OnTaskFinish"].([]any)
	if len(hooks) != 1 || hooks[0] != "b" {
		t.Fatalf("array should be replaced, got %#v", hooks)
	}
	headers := obj["Agent"].(map[string]any)["Fetch"].(map[string]any)["RewriteHeaders"].(map[string]any)
	if _, ok := headers["kill"]; ok {
		t.Fatal("null patch should delete the map key")
	}
	x := headers["x"].(map[string]any)
	if x["A"] != "1" || x["B"] != "2" {
		t.Fatalf("same-key map merge = %#v", x)
	}

	cfg := For(dir)
	if got := cfg.Hooks.OnTaskFinish; len(got) != 2 || got[0] != "global-hook" || got[1] != "b" {
		t.Fatalf("effective slice append = %#v", got)
	}
	if got := cfg.Agent.Fetch.RewriteHeaders["x"]; got["A"] != "1" || got["B"] != "2" {
		t.Fatalf("effective nested map merge = %#v", got)
	}
}

func TestApplyOverridePatchRejectsInvalidExistingFile(t *testing.T) {
	setupOverrideBase(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".alkaid0", "override.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyOverridePatch(dir, json.RawMessage(`{"ThemeID":1}`)); err == nil {
		t.Fatal("invalid existing override must not be overwritten")
	}
}
