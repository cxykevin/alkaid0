package file

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cxykevin/alkaid0-command-runner/sandbox"
	"github.com/cxykevin/alkaid0/storage"
	"github.com/cxykevin/alkaid0/storage/structs"
	_ "github.com/cxykevin/alkaid0/tools/tools/task" // 注册 @task 虚拟内容提供者
	"github.com/cxykevin/alkaid0/tools/tools/trace"
)

func init() {
	// 测试专用的虚拟对象：内容固定，src/dst 校验都靠它判断"虚拟路径"。
	trace.RegisterVirtualContent("@filetest", func(*structs.Chats) (string, bool) {
		return "virtual payload\n", true
	})
}

func newSession(t *testing.T) (*structs.Chats, string) {
	t.Helper()
	dir := t.TempDir()
	return &structs.Chats{ID: 1, Root: dir, CurrentActivatePath: "."}, dir
}

func makeArgs(kv map[string]any) map[string]*any {
	out := make(map[string]*any, len(kv))
	for k, v := range kv {
		val := any(v)
		out[k] = &val
	}
	return out
}

func run(t *testing.T, session *structs.Chats, kv map[string]any) map[string]any {
	t.Helper()
	_, _, ret, err := runFile(session, makeArgs(kv), nil)
	if err != nil {
		t.Fatalf("runFile returned error: %v", err)
	}
	out := make(map[string]any, len(ret))
	for k, v := range ret {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

func wantOK(t *testing.T, res map[string]any) {
	t.Helper()
	if ok, _ := res["success"].(bool); !ok {
		t.Fatalf("expected success=true, got %#v", res)
	}
}

// TestSensitiveSourceGuard 覆盖 V-10：read/edit 靠 reject.expr 拦敏感文件，
// 但 file 的参数是 src/dst，规则覆盖不到，必须由工具自己挡住"改名洗白"。
func TestSensitiveSourceGuard(t *testing.T) {
	session, dir := newSession(t)
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rejected := []map[string]any{
		// 转存进 .alkaid0/temp：read 对临时目录放行，是成本最低的一条绕过链。
		{"type": "move", "src": ".env", "dst": ".alkaid0/temp/a.txt"},
		// 改名/复制成普通名字，read 的敏感文件名规则随之失效。
		{"type": "move", "src": ".env", "dst": "leak.txt"},
		{"type": "copy", "src": ".env", "dst": "leak.txt"},
		// link 一个普通名字指向 .env，读链接名同样绕过规则。
		{"type": "link", "src": ".env", "dst": "public.txt"},
	}
	for _, kv := range rejected {
		res := run(t, session, kv)
		if ok, _ := res["success"].(bool); ok {
			t.Fatalf("%v must be rejected, got %#v", kv, res)
		}
	}
	if body, err := os.ReadFile(envPath); err != nil || string(body) != "TOKEN=secret\n" {
		t.Fatalf("source must stay untouched, body=%q err=%v", body, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "leak.txt")); !os.IsNotExist(err) {
		t.Fatalf("leak.txt must not exist, err=%v", err)
	}

	// 改名为另一个敏感路径等于给密钥改名：内容仍在 read/edit 规则覆盖下，允许。
	wantOK(t, run(t, session, map[string]any{"type": "move", "src": ".env", "dst": "deploy/.env.backup"}))
	if _, err := os.Stat(filepath.Join(dir, "deploy", ".env.backup")); err != nil {
		t.Fatalf("renamed sensitive file missing: %v", err)
	}

	// 普通文件不受影响。
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantOK(t, run(t, session, map[string]any{"type": "copy", "src": "main.go", "dst": "copy.go"}))

	// 删除（@trash）不产生可读副本，仍然允许。
	wantOK(t, run(t, session, map[string]any{"type": "move", "src": "deploy/.env.backup", "dst": "@trash"}))

	// 挂载凭据目录同样拒绝：mount 会把目标整体纳入沙盒可写白名单。
	sshDir := filepath.Join(dir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	res := run(t, session, map[string]any{"type": "mount", "src": sshDir, "dst": "keys"})
	if ok, _ := res["success"].(bool); ok {
		t.Fatalf("mounting a credential directory must be rejected, got %#v", res)
	}
}

func wantErr(t *testing.T, res map[string]any, substr string) {
	t.Helper()
	if ok, _ := res["success"].(bool); ok {
		t.Fatalf("expected failure, got %#v", res)
	}
	msg, _ := res["error"].(string)
	if !strings.Contains(msg, substr) {
		t.Fatalf("error %q does not contain %q", msg, substr)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCopyFileCreatesParents(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "hello")

	res := run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "sub/dir/b.txt"})
	wantOK(t, res)
	if got := readFile(t, filepath.Join(dir, "sub", "dir", "b.txt")); got != "hello" {
		t.Fatalf("copied content = %q, want %q", got, "hello")
	}
}

func TestCopyDirectoryRecursive(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "src", "a.txt"), "A")
	writeFile(t, filepath.Join(dir, "src", "nested", "b.txt"), "B")

	res := run(t, s, map[string]any{"type": "copy", "src": "src", "dst": "out"})
	wantOK(t, res)
	if got := readFile(t, filepath.Join(dir, "out", "a.txt")); got != "A" {
		t.Fatalf("out/a.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "out", "nested", "b.txt")); got != "B" {
		t.Fatalf("out/nested/b.txt = %q", got)
	}
}

func TestCopyReportsProgress(t *testing.T) {
	s, dir := newSession(t)
	s.SetCurrentMessageID(7)

	var mu sync.Mutex
	var messages []string
	s.SetToolProgressFn(func(toolCallID, toolName, content string) {
		mu.Lock()
		messages = append(messages, toolCallID+"|"+toolName+"|"+content)
		mu.Unlock()
	})

	payload := make([]byte, progressMinBytes+1024*1024)
	writeFile(t, filepath.Join(dir, "big.bin"), string(payload))
	res := run(t, s, map[string]any{"type": "copy", "src": "big.bin", "dst": "big.copy", "_id": "tid"})
	wantOK(t, res)

	mu.Lock()
	defer mu.Unlock()
	if len(messages) == 0 {
		t.Fatal("expected at least one progress update")
	}
	if !strings.HasPrefix(messages[0], "call_1_7_tid|file|copy ") || !strings.Contains(messages[0], "%") {
		t.Fatalf("unexpected progress message: %q", messages[0])
	}
}

func TestMoveFileOverwritesDestination(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")
	writeFile(t, filepath.Join(dir, "b.txt"), "B")

	res := run(t, s, map[string]any{"type": "move", "src": "a.txt", "dst": "b.txt"})
	wantOK(t, res)
	if _, err := os.Lstat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("source still exists: %v", err)
	}
	if got := readFile(t, filepath.Join(dir, "b.txt")); got != "A" {
		t.Fatalf("destination content = %q, want A", got)
	}
}

func TestMoveDirectory(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "src", "a.txt"), "A")

	res := run(t, s, map[string]any{"type": "move", "src": "src", "dst": "dst"})
	wantOK(t, res)
	if _, err := os.Lstat(filepath.Join(dir, "src")); !os.IsNotExist(err) {
		t.Fatalf("source dir still exists: %v", err)
	}
	if got := readFile(t, filepath.Join(dir, "dst", "a.txt")); got != "A" {
		t.Fatalf("dst/a.txt = %q", got)
	}
}

func TestMoveToTrashDeletesFileAndDirectory(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "old.log"), "x")
	writeFile(t, filepath.Join(dir, "olddir", "a.txt"), "y")

	res := run(t, s, map[string]any{"type": "move", "src": "old.log", "dst": "@trash"})
	wantOK(t, res)
	if _, err := os.Lstat(filepath.Join(dir, "old.log")); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}

	res = run(t, s, map[string]any{"type": "move", "src": "olddir", "dst": "@trash"})
	wantOK(t, res)
	if _, err := os.Lstat(filepath.Join(dir, "olddir")); !os.IsNotExist(err) {
		t.Fatalf("directory still exists: %v", err)
	}
}

func TestTrashOnlyForMove(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "@trash"}), `@trash is only supported when type="move"`)
	wantErr(t, run(t, s, map[string]any{"type": "link", "src": "a.txt", "dst": "@trash"}), "real file path")
}

func TestLinkCreatesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "target.txt"), "T")

	res := run(t, s, map[string]any{"type": "link", "src": "target.txt", "dst": "link.txt"})
	wantOK(t, res)

	link := filepath.Join(dir, "link.txt")
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("destination is not a symlink")
	}
	if got := readFile(t, link); got != "T" {
		t.Fatalf("symlink content = %q", got)
	}
	if target, _ := os.Readlink(link); target != "target.txt" {
		t.Fatalf("symlink target = %q, want relative target.txt", target)
	}

	wantErr(t, run(t, s, map[string]any{"type": "link", "src": "target.txt", "dst": "link.txt"}), "already exists")
}

func TestLinkRejectsVirtualPaths(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")

	wantErr(t, run(t, s, map[string]any{"type": "link", "src": "@filetest", "dst": "out.txt"}), "virtual source")
	wantErr(t, run(t, s, map[string]any{"type": "link", "src": "a.txt", "dst": "@filetest"}), "real file path")
}

func TestVirtualSourceWritesFile(t *testing.T) {
	s, dir := newSession(t)

	res := run(t, s, map[string]any{"type": "copy", "src": "@filetest", "dst": "out/v.txt"})
	wantOK(t, res)
	if got := readFile(t, filepath.Join(dir, "out", "v.txt")); got != "virtual payload\n" {
		t.Fatalf("virtual output = %q", got)
	}

	res = run(t, s, map[string]any{"type": "move", "src": "@filetest", "dst": "out/m.txt"})
	wantOK(t, res)
	if got := readFile(t, filepath.Join(dir, "out", "m.txt")); got != "virtual payload\n" {
		t.Fatalf("virtual move output = %q", got)
	}
}

// TestTempObjectSource 验证 @temp/*（run/fetch 的输出）可以作为文本源转存成工作区文件。
func TestTempObjectSource(t *testing.T) {
	s, dir := newSession(t)
	db, err := storage.InitDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
	})
	chat := &structs.Chats{}
	if err := db.Create(chat).Error; err != nil {
		t.Fatal(err)
	}
	s.ID = chat.ID
	s.DB = db
	if err := db.Create(&structs.ReferFiles{
		ChatID:   chat.ID,
		Path:     "run/7",
		Content:  "line1\nline2\n",
		ReadOnly: true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	res := run(t, s, map[string]any{"type": "copy", "src": "@temp/run/7", "dst": "out.txt"})
	wantOK(t, res)
	if got := readFile(t, filepath.Join(dir, "out.txt")); got != "line1\nline2\n" {
		t.Fatalf("@temp output = %q", got)
	}

	// 不存在的临时对象
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "@temp/run/404", "dst": "missing.txt"}), "empty or unavailable")

	// 临时对象没有实体可删，move @trash 不允许
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "@temp/run/7", "dst": "@trash"}), "virtual source")

	// link/mount 不接受临时对象
	wantErr(t, run(t, s, map[string]any{"type": "link", "src": "@temp/run/7", "dst": "link.txt"}), "does not support a virtual source path")
}

func TestVirtualTaskSource(t *testing.T) {
	s, dir := newSession(t)
	s.Task = "- [ ] demo task"

	res := run(t, s, map[string]any{"type": "copy", "src": "@task", "dst": "TASK.md"})
	wantOK(t, res)
	got := readFile(t, filepath.Join(dir, "TASK.md"))
	if !strings.Contains(got, "demo task") {
		t.Fatalf("@task output does not contain the task text: %q", got)
	}
}

func TestVirtualSourceToTrashRejected(t *testing.T) {
	s, _ := newSession(t)
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "@filetest", "dst": "@trash"}), "virtual source")
}

func TestDestinationVirtualRejected(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "@filetest"}), "dst cannot be a virtual object")
}

func TestWorkspaceEscapeRejected(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "../a.txt", "dst": "b.txt"}), "..")
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "/tmp/b.txt"}), "relative")
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": ".alkaid0/b.txt"}), ".alkaid0")
}

func TestCopyOntoDirectoryRejected(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")
	writeFile(t, filepath.Join(dir, "sub", "x.txt"), "X")

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "sub"}), "destination is a directory")
}

func TestTerminalDestinationRequiresRunningJob(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "@temp/run/1"}), "run id not found")
}

func TestInvalidParameters(t *testing.T) {
	s, _ := newSession(t)
	wantErr(t, run(t, s, map[string]any{"type": "rename", "src": "a", "dst": "b"}), "unknown type")
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a"}), "dst is required")
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "@trash", "dst": "a"}), "src cannot be @trash")
}

func TestSamePathRejected(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "a.txt"), "A")
	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "a.txt", "dst": "a.txt"}), "same path")
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "a.txt", "dst": "./a.txt"}), "same path")
}

func TestCopyOrMoveIntoItselfRejected(t *testing.T) {
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "src", "a.txt"), "A")

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "src", "dst": "src/sub"}), "inside the source")
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "src", "dst": "src/sub"}), "inside the source")
}

// TestCopyOrMoveThroughSymlinkIntoSourceRejected 目录自嵌套检查必须解析真实路径：
// dst 的字面路径不在 src 下，但其符号链接父目录指向 src 内部时仍然会递归复制自身。
func TestCopyOrMoveThroughSymlinkIntoSourceRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	writeFile(t, filepath.Join(dir, "src", "sub", "a.txt"), "A")
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(filepath.Join("src", "sub"), alias); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	wantErr(t, run(t, s, map[string]any{"type": "copy", "src": "src", "dst": "alias/new"}), "inside the source")
	wantErr(t, run(t, s, map[string]any{"type": "move", "src": "src", "dst": "alias/new"}), "inside the source")
}

func TestMountCreatesLinkAndRegistersTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	outside := t.TempDir()

	res := run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"})
	wantOK(t, res)

	link := filepath.Join(dir, "data.alkmount")
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("mount link not created: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mount destination is not a symlink: %v", info.Mode())
	}
	if target, err := os.Readlink(link); err != nil || target != outside {
		t.Fatalf("mount link target = %q, %v; want %q", target, err, outside)
	}

	entries := sandbox.LoadMounts(dir)
	if len(entries) != 1 || entries[0].Name != "data" {
		t.Fatalf("mount table = %#v, want one entry named data", entries)
	}
	if targets := sandbox.MountTargets(dir); len(targets) != 1 {
		t.Fatalf("mount targets = %v, want exactly one", targets)
	}
}

func TestMountRejectsInvalidRequests(t *testing.T) {
	s, dir := newSession(t)
	outside := t.TempDir()
	plain := filepath.Join(dir, "plain.txt")
	writeFile(t, plain, "x")

	// src 必须是绝对目录
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": "relative/dir", "dst": "data"}), "absolute")
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": filepath.Join(dir, "missing"), "dst": "data"}), "not found")
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": plain, "dst": "data"}), "not a directory")
	// dst 只允许字母数字下划线
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data-dir"}), "letters, digits and underscores")
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "../data"}), "letters, digits and underscores")

	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	// 同名挂载链接允许覆盖（AI 可以补一条 mount 修正失效挂载）。
	wantOK(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}))
	wantOK(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}))
	if entries := sandbox.LoadMounts(dir); len(entries) != 1 {
		t.Fatalf("mount table = %#v, want a single entry", entries)
	}

	// 普通文件占位时拒绝覆盖，绝不误删工作区内容。
	link := filepath.Join(dir, "data.alkmount")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	writeFile(t, link, "not a link")
	wantErr(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}), "not a mount link")
	if got := readFile(t, link); got != "not a link" {
		t.Fatalf("plain file must be kept, got %q", got)
	}
}

func TestMountReclaimedByMoveToTrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	outside := t.TempDir()
	wantOK(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}))

	res := run(t, s, map[string]any{"type": "move", "src": "data.alkmount", "dst": "@trash"})
	wantOK(t, res)
	if msg, _ := res["message"].(string); msg != "mount reclaimed" {
		t.Fatalf("message = %q, want mount reclaimed", msg)
	}
	if _, err := os.Lstat(filepath.Join(dir, "data.alkmount")); !os.IsNotExist(err) {
		t.Fatalf("mount link still exists: %v", err)
	}
	if entries := sandbox.LoadMounts(dir); len(entries) != 0 {
		t.Fatalf("mount table = %#v, want empty", entries)
	}
}

func TestMountReclaimFallsBackToWorkspaceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	outside := t.TempDir()
	wantOK(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}))
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 子激活路径里没有 data.alkmount：回退到工作区根回收。
	sub := &structs.Chats{ID: s.ID, Root: s.Root, CurrentActivatePath: "sub"}
	res := run(t, sub, map[string]any{"type": "move", "src": "data.alkmount", "dst": "@trash"})
	wantOK(t, res)
	if _, err := os.Lstat(filepath.Join(dir, "data.alkmount")); !os.IsNotExist(err) {
		t.Fatalf("mount link still exists: %v", err)
	}
	if entries := sandbox.LoadMounts(dir); len(entries) != 0 {
		t.Fatalf("mount table = %#v, want empty", entries)
	}
}

func TestMoveToTrashDoesNotUnbindPlainFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks usually requires developer mode / privileges on Windows")
	}
	s, dir := newSession(t)
	outside := t.TempDir()
	wantOK(t, run(t, s, map[string]any{"type": "mount", "src": outside, "dst": "data"}))

	// 子目录里的同名普通文件不是挂载链接，删除它不能解绑挂载。
	writeFile(t, filepath.Join(dir, "sub", "data.alkmount"), "plain")
	sub := &structs.Chats{ID: s.ID, Root: s.Root, CurrentActivatePath: "sub"}
	wantOK(t, run(t, sub, map[string]any{"type": "move", "src": "data.alkmount", "dst": "@trash"}))

	if entries := sandbox.LoadMounts(dir); len(entries) != 1 {
		t.Fatalf("mount table = %#v, want the mount to stay bound", entries)
	}
	if _, err := os.Lstat(filepath.Join(dir, "data.alkmount")); err != nil {
		t.Fatalf("mount link must survive: %v", err)
	}
}

// TestCopySameFileRejected 覆盖「src/dst 指向同一 inode 但字面路径不同」：
// 符号链接、硬链接（以及大小写不敏感文件系统上的大小写变体）都必须拒绝。
// 旧实现只用 filepath.Clean 比较字符串，CopyWithProgress 会对 dst 先 O_TRUNC，
// 把源文件清空后仍返回 success。
func TestCopySameFileRejected(t *testing.T) {
	session, dir := newSession(t)
	const content = "package main\n"
	main := filepath.Join(dir, "main.go")
	if err := os.WriteFile(main, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		got, err := os.ReadFile(main)
		if err != nil {
			t.Fatalf("read source: %v", err)
		}
		if string(got) != content {
			t.Fatalf("source file was modified: %q", got)
		}
	}

	t.Run("symlink", func(t *testing.T) {
		alias := filepath.Join(dir, "alias.go")
		if err := os.Symlink("main.go", alias); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		res := run(t, session, map[string]any{"type": "copy", "src": "main.go", "dst": "alias.go"})
		wantErr(t, res, "refer to the same file")
		assertUnchanged(t)
	})

	t.Run("hardlink", func(t *testing.T) {
		hard := filepath.Join(dir, "hard.go")
		if err := os.Link(main, hard); err != nil {
			t.Skipf("hardlink unsupported: %v", err)
		}
		res := run(t, session, map[string]any{"type": "copy", "src": "main.go", "dst": "hard.go"})
		wantErr(t, res, "refer to the same file")
		assertUnchanged(t)
	})

	t.Run("case-insensitive", func(t *testing.T) {
		if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
			t.Skip("case-insensitive filesystem required")
		}
		res := run(t, session, map[string]any{"type": "copy", "src": "main.go", "dst": "MAIN.GO"})
		wantErr(t, res, "refer to the same file")
		assertUnchanged(t)
	})
}

// TestMoveLinkSameFileRejected 同一 inode 的 move/link 同样必须拒绝，
// 否则 move 会搬走源本身、link 会产生自引用。
func TestMoveLinkSameFileRejected(t *testing.T) {
	session, dir := newSession(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias.go")
	if err := os.Symlink("main.go", alias); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// move 走同 inode 防护（rename 覆盖链接会误伤源）；link 已有更明确的
	// "destination already exists"，同时避免生成自引用。
	res := run(t, session, map[string]any{"type": "move", "src": "main.go", "dst": "alias.go"})
	wantErr(t, res, "refer to the same file")
	res = run(t, session, map[string]any{"type": "link", "src": "main.go", "dst": "alias.go"})
	wantErr(t, res, "already exists")
}
