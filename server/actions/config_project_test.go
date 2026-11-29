package actions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
)

const projectTestConn = uint64(9401)

func setupProjectConfig(t *testing.T) (dir, sessionID string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".alkaid0"), 0o700); err != nil {
		t.Fatalf("create .alkaid0: %v", err)
	}
	const chatID uint32 = 42
	sessionID = cwd2SessionID(filepath.Clean(dir), chatID)
	bindedSessionOnConnMu.Lock()
	if bindedSessionOnConn == nil {
		bindedSessionOnConn = map[uint64][]string{}
	}
	bindedSessionOnConn[projectTestConn] = append(bindedSessionOnConn[projectTestConn], sessionID)
	bindedSessionOnConnMu.Unlock()
	t.Cleanup(func() {
		bindedSessionOnConnMu.Lock()
		list := bindedSessionOnConn[projectTestConn]
		kept := list[:0]
		for _, id := range list {
			if id != sessionID {
				kept = append(kept, id)
			}
		}
		if len(kept) == 0 {
			delete(bindedSessionOnConn, projectTestConn)
		} else {
			bindedSessionOnConn[projectTestConn] = kept
		}
		bindedSessionOnConnMu.Unlock()
		config.InvalidateWorkspace(dir)
	})
	return dir, sessionID
}

func TestConfigProjectSetAndGet(t *testing.T) {
	restore := configSetup(t)
	defer restore()
	dir, sessionID := setupProjectConfig(t)

	globalBefore := config.GlobalConfigSafe().ThemeID
	patch := json.RawMessage(`{"ThemeID":7,"Agent":{"Fetch":{"RewriteHeaders":{"p":{"X":"1"}}}}}`)
	if _, err := ConfigSet(ConfigSetRequest{Config: patch, Project: true, SessionID: sessionID}, nil, projectTestConn); err != nil {
		t.Fatalf("ConfigSet project: %v", err)
	}

	path := config.OverridePath(dir)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat override: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("override perm = %04o, want 0600", perm)
		}
	}
	if got := config.For(dir).ThemeID; got != 7 {
		t.Fatalf("project ThemeID = %d", got)
	}
	if got := config.GlobalConfigSafe().ThemeID; got != globalBefore {
		t.Fatalf("global ThemeID was polluted: %d -> %d", globalBefore, got)
	}

	// 全局配置文件不得包含项目 override 内容。
	globalFile, err := os.ReadFile(filepath.Join(filepath.Dir(config.Path()), "config.json"))
	if err == nil && json.Valid(globalFile) {
		var obj map[string]any
		_ = json.Unmarshal(globalFile, &obj)
		if obj["ThemeID"] == float64(7) {
			t.Fatal("global config file contains project override value")
		}
	}

	resp, err := ConfigGet(ConfigGetRequest{Project: true, SessionID: sessionID}, nil, projectTestConn)
	if err != nil {
		t.Fatalf("ConfigGet project: %v", err)
	}
	if resp.Project == nil || !resp.Project.Applied || resp.Project.Path != path {
		t.Fatalf("project view = %+v", resp.Project)
	}
	var effective cfgStructs.Config
	if err := json.Unmarshal(resp.Config, &effective); err != nil {
		t.Fatalf("decode effective config: %v", err)
	}
	if effective.ThemeID != 7 {
		t.Fatalf("effective ThemeID = %d", effective.ThemeID)
	}
	var raw map[string]any
	if err := json.Unmarshal(resp.Project.Override, &raw); err != nil {
		t.Fatalf("decode raw override: %v", err)
	}
	if raw["ThemeID"] != float64(7) {
		t.Fatalf("raw override = %s", resp.Project.Override)
	}
}

func TestConfigProjectRejectsUnboundSession(t *testing.T) {
	restore := configSetup(t)
	defer restore()
	_, sessionID := setupProjectConfig(t)
	const otherConn = uint64(9402)

	if _, err := ConfigGet(ConfigGetRequest{Project: true, SessionID: sessionID}, nil, otherConn); err == nil {
		t.Fatal("unbound connection must not read project config")
	}
	if _, err := ConfigSet(ConfigSetRequest{Config: json.RawMessage(`{"ThemeID":1}`), Project: true, SessionID: sessionID}, nil, otherConn); err == nil {
		t.Fatal("unbound connection must not write project config")
	}
}

func TestConfigProjectWorkspacesDoNotPolluteEachOther(t *testing.T) {
	restore := configSetup(t)
	defer restore()
	dirA, sidA := setupProjectConfig(t)
	dirB, sidB := setupProjectConfig(t)

	if _, err := ConfigSet(ConfigSetRequest{Config: json.RawMessage(`{"ThemeID":11}`), Project: true, SessionID: sidA}, nil, projectTestConn); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigSet(ConfigSetRequest{Config: json.RawMessage(`{"ThemeID":22}`), Project: true, SessionID: sidB}, nil, projectTestConn); err != nil {
		t.Fatal(err)
	}
	if got := config.For(dirA).ThemeID; got != 11 {
		t.Fatalf("workspace A ThemeID = %d", got)
	}
	if got := config.For(dirB).ThemeID; got != 22 {
		t.Fatalf("workspace B ThemeID = %d", got)
	}
}
