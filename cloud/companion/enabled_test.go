//go:build enable_companion

package companion

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/product"
)

// TestHostname 默认节点名是 alk-<主机名>，显式配置原样使用。
func TestHostname(t *testing.T) {
	if got := hostname(structs.CompanionConfig{Hostname: "my-node"}); got != "my-node" {
		t.Fatalf("explicit hostname = %q, want my-node", got)
	}
	got := hostname(structs.CompanionConfig{})
	if !strings.HasPrefix(got, "alk-") {
		t.Fatalf("default hostname = %q, want alk- prefix", got)
	}
	if len(got) <= len("alk-") {
		t.Fatalf("default hostname = %q, want non-empty suffix", got)
	}
	if strings.ToLower(got) != got {
		t.Fatalf("default hostname = %q, want lowercase DNS label", got)
	}
}

// TestStateDir 显式目录原样使用；默认落在配置目录下的 companion。
func TestStateDir(t *testing.T) {
	if got := stateDir(structs.CompanionConfig{StateDir: "/tmp/x"}); got != "/tmp/x" {
		t.Fatalf("explicit state dir = %q, want /tmp/x", got)
	}
	got := stateDir(structs.CompanionConfig{})
	if got != stateDirName && !strings.HasSuffix(got, string(filepath.Separator)+stateDirName) {
		t.Fatalf("default state dir = %q, want .../companion", got)
	}
}

// TestBuildURL 域名优先、退化到 IP，路径补前导斜杠，带 key。
func TestBuildURL(t *testing.T) {
	srv := structs.RPCConfig{Port: 7433, Path: "/acp", Key: "k1"}
	if got := buildURL("alk-x.tail.ts.net", []string{"100.64.0.1"}, srv); got != "http://alk-x.tail.ts.net:7433/acp?key=k1" {
		t.Fatalf("dns url = %q", got)
	}
	if got := buildURL("", []string{"100.64.0.1"}, srv); got != "http://100.64.0.1:7433/acp?key=k1" {
		t.Fatalf("ip url = %q", got)
	}
	srv.Path = "acp"
	if got := buildURL("", []string{"100.64.0.1"}, srv); got != "http://100.64.0.1:7433/acp?key=k1" {
		t.Fatalf("path without slash = %q", got)
	}
	if got := buildURL("", nil, srv); got != "" {
		t.Fatalf("no host url = %q, want empty", got)
	}
}

// TestFingerprintChanges 任一影响节点的字段变化都要改变指纹。
func TestFingerprintChanges(t *testing.T) {
	baseCfg := structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "a", ControlURL: "c"}
	baseSrv := structs.RPCConfig{Port: 7433, Path: "/acp", Key: "k"}
	base := fingerprint(baseCfg, baseSrv)

	cases := map[string]string{
		"enable":   fingerprint(structs.CompanionConfig{Enable: false, Hostname: "h", AuthKey: "a", ControlURL: "c"}, baseSrv),
		"authkey":  fingerprint(structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "b", ControlURL: "c"}, baseSrv),
		"control":  fingerprint(structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "a", ControlURL: "d"}, baseSrv),
		"domains":  fingerprint(structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "a", ControlURL: "c", TrustedDomains: []string{"example.com"}}, baseSrv),
		"login":    fingerprint(structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "a", ControlURL: "c", LoginURL: "l"}, baseSrv),
		"statedir": fingerprint(structs.CompanionConfig{Enable: true, Hostname: "h", AuthKey: "a", ControlURL: "c", StateDir: "/s"}, baseSrv),
		"port":     fingerprint(baseCfg, structs.RPCConfig{Port: 7434, Path: "/acp", Key: "k"}),
		"path":     fingerprint(baseCfg, structs.RPCConfig{Port: 7433, Path: "/acp2", Key: "k"}),
		"key":      fingerprint(baseCfg, structs.RPCConfig{Port: 7433, Path: "/acp", Key: "k2"}),
	}
	for name, got := range cases {
		if got == base {
			t.Fatalf("%s change did not affect fingerprint", name)
		}
	}
	if fingerprint(baseCfg, baseSrv) != base {
		t.Fatal("fingerprint is not stable for identical config")
	}
}

// TestNextBackoff 指数翻倍、无实际上限、防溢出。
func TestNextBackoff(t *testing.T) {
	if got := nextBackoff(0); got != initialBackoff {
		t.Fatalf("nextBackoff(0) = %v, want %v", got, initialBackoff)
	}
	d := initialBackoff
	for i := 0; i < 10; i++ {
		next := nextBackoff(d)
		if next != d*2 {
			t.Fatalf("nextBackoff(%v) = %v, want %v", d, next, d*2)
		}
		d = next
	}
	if got := nextBackoff(maxBackoff); got != maxBackoff {
		t.Fatalf("nextBackoff(max) = %v, want %v", got, maxBackoff)
	}
	if got := nextBackoff(maxBackoff / 2); got != maxBackoff {
		t.Fatalf("nextBackoff(max/2) = %v, want %v", got, maxBackoff)
	}
}

// TestIsAuthFailure 认证类错误不重试；普通网络错误要重试。
func TestIsAuthFailure(t *testing.T) {
	if !isAuthFailure(errors.New("boom"), "https://login.example.com/a") {
		t.Fatal("non-empty login url must be treated as auth failure")
	}
	for _, msg := range []string{
		"needs login", "backend: invalid authkey", "401 unauthorized",
		"403 forbidden", "permission denied", "not logged in",
	} {
		if !isAuthFailure(errors.New(msg), "") {
			t.Fatalf("%q must be treated as auth failure", msg)
		}
	}
	for _, msg := range []string{"connection refused", "i/o timeout", "no route to host"} {
		if isAuthFailure(errors.New(msg), "") {
			t.Fatalf("%q must be retried, not treated as auth failure", msg)
		}
	}
	if isAuthFailure(nil, "") {
		t.Fatal("nil error must not be auth failure")
	}
}

// TestBuildServer 校验配置到 tslite.Server 的字段映射（不联网）。
func TestBuildServer(t *testing.T) {
	cfg := structs.CompanionConfig{
		Hostname:       "alk-demo",
		AuthKey:        "tskey-abc",
		ControlURL:     "https://headscale.example.com",
		TrustedDomains: []string{"example.com", "example.net"},
		LoginURL:       "https://login.example.com",
		StateDir:       "/tmp/companion-state",
	}
	authURL := func(string) {}
	srv := buildServer(cfg, authURL)

	if srv.Dir != cfg.StateDir {
		t.Fatalf("Dir = %q, want %q", srv.Dir, cfg.StateDir)
	}
	if srv.Hostname != cfg.Hostname {
		t.Fatalf("Hostname = %q, want %q", srv.Hostname, cfg.Hostname)
	}
	if srv.AuthKey != cfg.AuthKey {
		t.Fatalf("AuthKey = %q, want %q", srv.AuthKey, cfg.AuthKey)
	}
	if srv.ControlURL != cfg.ControlURL {
		t.Fatalf("ControlURL = %q, want %q", srv.ControlURL, cfg.ControlURL)
	}
	if srv.AuthURL == nil {
		t.Fatal("AuthURL callback must be wired")
	}
	// UA 必须与普通网络请求一致。
	if srv.TSLite.UserAgent != product.UserAgent {
		t.Fatalf("UserAgent = %q, want %q", srv.TSLite.UserAgent, product.UserAgent)
	}
	// 白名单必须整体透传（tslite 非空即替换默认 tailscale.com/tailscale.io）。
	if len(srv.TSLite.TrustedDomains) != 2 ||
		srv.TSLite.TrustedDomains[0] != "example.com" ||
		srv.TSLite.TrustedDomains[1] != "example.net" {
		t.Fatalf("TrustedDomains = %v, want the configured list verbatim", srv.TSLite.TrustedDomains)
	}
	if srv.TSLite.LoginURL != cfg.LoginURL {
		t.Fatalf("LoginURL = %q, want %q", srv.TSLite.LoginURL, cfg.LoginURL)
	}

	// 未配置白名单时保持空（tslite 用默认值）。
	empty := buildServer(structs.CompanionConfig{}, authURL)
	if len(empty.TSLite.TrustedDomains) != 0 {
		t.Fatalf("default TrustedDomains = %v, want empty (tslite defaults)", empty.TSLite.TrustedDomains)
	}
}
