//go:build enable_companion

package companion

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/notify"
	"github.com/cxykevin/alkaid0/product"
	"github.com/cxykevin/tslite"
)

var logger = log.New("cloud/companion")

const (
	// upTimeout 单次"连接 tailnet 并等服务就绪"的上限。Up 在 NeedsLogin
	// 状态下不会自己返回（上游 TODO），所以必须有超时兜底。
	upTimeout = 60 * time.Second
	// hostnamePrefix 节点名前缀：客户端按 alk- 前缀探测随行节点。
	hostnamePrefix = "alk-"
	// stateDirName 默认状态目录名（位于配置目录下）。
	stateDirName = "companion"
)

// manager 串行管理节点生命周期。
//
// 只有 run goroutine 会创建 / 销毁节点；配置变更（signal）只负责取消当前
// 尝试并唤醒 loop，避免与 teardown 竞争。
type manager struct {
	handler http.Handler
	wake    chan struct{}

	mu      sync.Mutex
	cancel  context.CancelFunc // 取消进行中的尝试（Up / Serve）
	httpSrv *http.Server
	ln      net.Listener
	srv     *tslite.Server
	// activeFP 当前这次尝试使用的配置指纹；空表示没有进行中的尝试。
	activeFP string

	loginURL string
}

var startOnce sync.Once

// Start 启动随行。handler 是应用内 7 层复用的 ACP HTTP 处理器。
//
// 不阻塞：节点在后台连接，状态通过进程级通知与 alk.cxykevin.top/companion/status
// 暴露。可安全重复调用（后续调用忽略）。
func Start(handler http.Handler) {
	storeStatus(func(s *Status) { s.Compiled = true })

	startOnce.Do(func() {
		m := &manager{handler: handler, wake: make(chan struct{}, 1)}
		config.AddReloadHook(m.signal)
		go m.run()
	})
}

// signal 通知 loop 重新读取配置（立即重建节点）。
//
// 配置指纹没变时直接返回：Save() 每次都会触发钩子，没必要为此重建连接。
func (m *manager) signal() {
	cur := config.GlobalConfigSafe()
	fp := fingerprint(cur.Cloud.Companion, cur.Server)

	m.mu.Lock()
	same := m.activeFP != "" && m.activeFP == fp
	cancel := m.cancel
	m.mu.Unlock()
	if same {
		return
	}
	if cancel != nil {
		cancel()
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// wait 等待唤醒；d<=0 表示无限等待。返回 true 表示被唤醒。
func (m *manager) wait(d time.Duration) bool {
	if d <= 0 {
		<-m.wake
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-m.wake:
		return true
	case <-timer.C:
		return false
	}
}

func (m *manager) run() {
	backoff := initialBackoff
	for {
		cfg := config.GlobalConfigSafe()

		storeStatus(func(s *Status) {
			s.Enabled = cfg.Cloud.Companion.Enable
			s.Hostname = hostname(cfg.Cloud.Companion)
		})

		if !cfg.Cloud.Companion.Enable {
			m.teardown()
			storeStatus(func(s *Status) {
				s.Running = false
				s.URL = ""
				s.Error = ""
			})
			notify.Default().Clear(NotifyAPI)
			backoff = initialBackoff
			m.wait(0)
			continue
		}
		if cfg.Server.Key == "" {
			m.teardown()
			storeStatus(func(s *Status) { s.Running = false })
			report(msgServerKeyMissing, notify.StatusError,
				"Companion not started",
				"The companion node was not started because the ACP server key is empty: anyone on the tailnet could drive this server.",
				"", nil)
			backoff = initialBackoff
			m.wait(0)
			continue
		}

		fp := fingerprint(cfg.Cloud.Companion, cfg.Server)
		err, interrupted := m.serve(cfg.Cloud.Companion, cfg.Server, fp)
		if interrupted {
			backoff = initialBackoff
			continue
		}
		if err == nil {
			continue
		}

		m.teardown()
		loginURL := m.loginURLSnapshot()
		if isAuthFailure(err, loginURL) {
			// 认证失败不重试：等配置变更（换 authkey / 控制平面）再说。
			storeStatus(func(s *Status) { s.Running = false; s.Error = err.Error() })
			report(msgAuthFailed, notify.StatusError,
				"Companion authentication failed",
				"The companion node could not authenticate to the control server. Fix the auth key or control URL and it will retry automatically.",
				err.Error(),
				map[string]string{"authKeySet": strconv.FormatBool(cfg.Cloud.Companion.AuthKey != "")})
			backoff = initialBackoff
			m.wait(0)
			continue
		}

		storeStatus(func(s *Status) { s.Running = false; s.Error = err.Error() })
		report(msgRetrying, notify.StatusWarning,
			"Companion could not reach the tailnet, retrying",
			"The companion node could not join the tailnet; retrying with exponential backoff.",
			err.Error(),
			map[string]string{"backoff": backoff.String()})
		m.wait(backoff)
		backoff = nextBackoff(backoff)
	}
}

// serve 执行一次完整尝试；成功时阻塞到监听结束（被 signal 打断）或失败。
func (m *manager) serve(cfg structs.CompanionConfig, server structs.RPCConfig, fp string) (error, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.mu.Lock()
	m.cancel = cancel
	m.activeFP = fp
	m.loginURL = ""
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.cancel = nil
		m.activeFP = ""
		m.mu.Unlock()
	}()

	srv := buildServer(cfg, m.onAuthURL)
	m.mu.Lock()
	m.srv = srv
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if m.srv == srv {
			m.srv = nil
		}
		m.mu.Unlock()
	}()

	upCtx, upCancel := context.WithTimeout(ctx, upTimeout)
	_, err := srv.Up(upCtx)
	upCancel()
	if err != nil {
		if ctx.Err() != nil {
			_ = srv.Close()
			return nil, true
		}
		// 交互登录：Up 在 NeedsLogin 状态不会自己返回，超时是预期路径。
		// 这时节点仍在后台等待用户在浏览器里完成认证，不能销毁它，
		// 否则 ts_url.txt 里的链路会立刻失效。继续等登录真正完成。
		if errors.Is(err, context.DeadlineExceeded) && m.loginURLSnapshot() != "" {
			logger.Info("companion waiting for interactive login")
			if waitErr := awaitLogin(ctx, srv); waitErr != nil {
				_ = srv.Close()
				return fmt.Errorf("wait for login: %w", waitErr), ctx.Err() != nil
			}
		} else {
			_ = srv.Close()
			return fmt.Errorf("connect tailnet: %w", err), false
		}
	}
	if ctx.Err() != nil {
		_ = srv.Close()
		return nil, true
	}

	addr := fmt.Sprintf(":%d", server.Port)
	ln, err := srv.Listen("tcp", addr)
	if err != nil {
		_ = srv.Close()
		return fmt.Errorf("listen tailnet %s: %w", addr, err), ctx.Err() != nil
	}

	// 应用内 7 层：直接把同一个 HTTP 处理器挂到 tailnet listener 上，
	// 不经过 127.0.0.1 反向代理。WS 升级由 http.Server 的 Hijacker 支持。
	httpSrv := &http.Server{Handler: m.handler}
	m.mu.Lock()
	m.httpSrv = httpSrv
	m.ln = ln
	m.mu.Unlock()

	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Warn("companion http serve stopped: %v", err)
		}
	}()

	m.onRunning(srv, server)

	// 阻塞到配置变更 / 关闭。
	m.wait(0)
	m.teardown()
	return nil, true
}

// awaitLogin 等待交互登录后的节点真正拿到 tailnet 地址。
//
// 只用于 Up 因等待登录而超时的场景：此时 tslite 节点仍在后台轮询登录
// 状态，用户批准后 BackendState 会变成 Running 并分配地址。
func awaitLogin(ctx context.Context, srv *tslite.Server) error {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		if ip4, ip6 := srv.TailscaleIPs(); ip4.IsValid() || ip6.IsValid() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// buildServer 按配置构造 tslite 节点。
func buildServer(cfg structs.CompanionConfig, authURL func(string)) *tslite.Server {
	return &tslite.Server{
		Dir:        stateDir(cfg),
		Hostname:   hostname(cfg),
		AuthKey:    cfg.AuthKey,
		ControlURL: cfg.ControlURL,
		// 显式使用系统拨号器。tslite 默认走 netns 拨号器（SO_BINDTODEVICE
		// 绑定它探测到的默认网卡），在 Clash TUN / VPN 这类策略路由环境里
		// 会绕过路由表，控制面的 /key 请求会永久挂起，交互登录因此拿不到
		// auth URL。普通 net.Dialer 跟随系统路由，兼容性更好。
		SystemDial: (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		Logf: func(format string, a ...any) {
			logger.Debug(format, a...)
		},
		UserLogf: func(format string, a ...any) {
			logger.Debug(format, a...)
		},
		AuthURL: authURL,
		TSLite: tslite.TSLiteConfig{
			// 与普通网络请求使用同一个 UA。
			UserAgent: product.UserAgent,
			// 非空即整体替换 tslite 默认的 tailscale.com / tailscale.io。
			TrustedDomains: cfg.TrustedDomains,
			LoginURL:       cfg.LoginURL,
		},
	}
}

// onRunning 记录成功状态并输出可直接使用的地址。
func (m *manager) onRunning(srv *tslite.Server, server structs.RPCConfig) {
	ips := tailnetIPs(srv)
	dnsName := certDomain(srv)
	url := buildURL(dnsName, ips, server)

	storeStatus(func(s *Status) {
		s.Running = true
		s.Hostname = hostname(config.GlobalConfigSafe().Cloud.Companion)
		s.DNSName = dnsName
		s.TailnetIPs = ips
		s.URL = url
		s.Error = ""
	})
	notify.Default().Clear(NotifyAPI)

	// 已经连上就不需要登录链接了。
	m.clearLoginURL()

	// 日志里的 key 会被全局脱敏成 ***，完整地址通过状态 RPC 获取。
	logger.Info("companion is up: %s", url)
}

// onAuthURL 处理交互登录链接：写 ts_url.txt + 通知 + 记录状态。
func (m *manager) onAuthURL(url string) {
	m.mu.Lock()
	m.loginURL = url
	m.mu.Unlock()

	storeStatus(func(s *Status) { s.LoginURL = url })
	writeLoginURL(url)
	logger.Warn("companion needs login: %s", url)

	report(msgAuthRequired, notify.StatusPending,
		"Companion waiting for login",
		"Open the login URL in a browser to finish tailnet authentication. The link is also written to "+LoginURLFileName+" next to the config file.",
		url,
		map[string]string{"loginURL": url, "file": LoginURLFileName})
}

// clearLoginURL 删除登录链接文件并清掉状态里的链接。
func (m *manager) clearLoginURL() {
	m.mu.Lock()
	m.loginURL = ""
	m.mu.Unlock()
	storeStatus(func(s *Status) { s.LoginURL = "" })
	if path := loginURLPath(); path != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logger.Debug("remove %s failed: %v", path, err)
		}
	}
}

func (m *manager) loginURLSnapshot() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginURL
}

// teardown 关闭当前节点。只由 run goroutine 调用。
func (m *manager) teardown() {
	m.mu.Lock()
	httpSrv, ln, srv := m.httpSrv, m.ln, m.srv
	m.httpSrv, m.ln, m.srv = nil, nil, nil
	m.mu.Unlock()

	if httpSrv != nil {
		_ = httpSrv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if srv != nil {
		// tslite 的 Start 会把错误永久缓存，所以每次重试都必须换新实例；
		// 这里关闭后该实例不会再被复用。
		if err := srv.Close(); err != nil && !strings.Contains(err.Error(), "closed") {
			logger.Debug("companion node close: %v", err)
		}
	}
	storeStatus(func(s *Status) { s.Running = false })
}

// hostname 返回节点主机名：配置优先，否则 alk-<本机主机名>。
func hostname(cfg structs.CompanionConfig) string {
	if h := strings.TrimSpace(cfg.Hostname); h != "" {
		return h
	}
	name, err := os.Hostname()
	if err != nil || strings.TrimSpace(name) == "" {
		name = "alkaid0"
	}
	// tailnet 主机名要求 DNS 标签：小写、无空白。
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			return r
		default:
			return '-'
		}
	}, name)
	name = strings.Trim(name, "-.")
	if name == "" {
		name = "alkaid0"
	}
	return hostnamePrefix + name
}

// stateDir 返回节点状态目录。
func stateDir(cfg structs.CompanionConfig) string {
	if d := strings.TrimSpace(cfg.StateDir); d != "" {
		return d
	}
	dir := filepath.Dir(config.Path())
	if dir == "" || dir == "." {
		return stateDirName
	}
	return filepath.Join(dir, stateDirName)
}

// loginURLPath 返回 ts_url.txt 的路径（配置文件同级目录）。
func loginURLPath() string {
	cfgPath := config.Path()
	if cfgPath == "" {
		return ""
	}
	dir := filepath.Dir(cfgPath)
	if dir == "" || dir == "." {
		return LoginURLFileName
	}
	return filepath.Join(dir, LoginURLFileName)
}

func writeLoginURL(url string) {
	path := loginURLPath()
	if path == "" || url == "" {
		return
	}
	if err := os.WriteFile(path, []byte(url+"\n"), 0600); err != nil {
		logger.Warn("write %s failed: %v", path, err)
	}
}

// tailnetIPs 返回节点的 tailnet 地址（IPv4 在前）。
func tailnetIPs(srv *tslite.Server) []string {
	ip4, ip6 := srv.TailscaleIPs()
	var out []string
	if ip4.IsValid() {
		out = append(out, ip4.String())
	}
	if ip6.IsValid() {
		out = append(out, ip6.String())
	}
	return out
}

// certDomain 返回 tailnet DNS 名（未开启 MagicDNS 时为空）。
func certDomain(srv *tslite.Server) string {
	domains := srv.CertDomains()
	if len(domains) == 0 {
		return ""
	}
	return domains[0]
}

// buildURL 拼出客户端可直接使用的完整地址（含 key）。
func buildURL(dnsName string, ips []string, server structs.RPCConfig) string {
	host := dnsName
	if host == "" && len(ips) > 0 {
		host = ips[0]
	}
	if host == "" {
		return ""
	}
	path := server.Path
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fmt.Sprintf("http://%s:%d%s?key=%s", host, server.Port, path, server.Key)
}

// fingerprint 判断生效配置是否变化（变化才重建节点）。
func fingerprint(cfg structs.CompanionConfig, server structs.RPCConfig) string {
	var b strings.Builder
	b.WriteString(strconv.FormatBool(cfg.Enable))
	b.WriteByte('|')
	b.WriteString(hostname(cfg))
	b.WriteByte('|')
	b.WriteString(cfg.AuthKey)
	b.WriteByte('|')
	b.WriteString(cfg.ControlURL)
	b.WriteByte('|')
	b.WriteString(strings.Join(cfg.TrustedDomains, ","))
	b.WriteByte('|')
	b.WriteString(cfg.LoginURL)
	b.WriteByte('|')
	b.WriteString(stateDir(cfg))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(int(server.Port)))
	b.WriteByte('|')
	b.WriteString(server.Path)
	b.WriteByte('|')
	b.WriteString(server.Key)
	return b.String()
}

// isAuthFailure 判断错误是否属于"认证类"（不重试，等配置变更）。
func isAuthFailure(err error, loginURL string) bool {
	if loginURL != "" {
		return true
	}
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, kw := range []string{
		"needs login", "needslogin", "auth", "unauthorized", "invalid key",
		"invalid authkey", "401", "403", "permission denied", "not logged in",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}
