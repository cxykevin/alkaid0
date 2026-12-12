package codebase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/config/structs"
)

func TestCheckIndexRoot(t *testing.T) {
	blocked := []string{
		"/",
		"/home",
		"/home/alice",
		"/home/alice/Desktop",
		"/home/alice/Desktop/project",
		"/home/alice/Downloads/archive",
		"/home/alice/下载",
		"/Users/bob",
		"/Users/bob/Documents",
		"/root",
		"/var",
		"/etc",
		"/etc/nginx",
		"/proc/self",
		"/sys/kernel",
		"/dev/shm",
		"/run/user",
		"/mnt",
		"/media",
		"/srv",
		"/opt",
		"/tmp",
		"/mnt/xdata/user/bob",
	}
	for _, p := range blocked {
		if err := checkIndexRoot(p); err == nil {
			t.Errorf("checkIndexRoot(%q) = nil, want rejection", p)
		}
	}

	allowed := []string{
		"/home/alice/project",
		"/home/alice/projects/foo",
		"/Users/bob/code/app",
		"/mnt/xdata/user/bob/work/app",
		"/opt/app",
		"/srv/site",
		"/root/project",
		"/tmp/build-root/sub",
		"/var/lib/alkaid0-test/code",
		"/workspace",
	}
	for _, p := range allowed {
		if err := checkIndexRoot(p); err != nil {
			t.Errorf("checkIndexRoot(%q) = %v, want allow", p, err)
		}
	}
}

func TestShouldSkipIndexDir(t *testing.T) {
	skip := []string{
		"/etc/nginx",
		"/proc/1",
		"/sys/class",
		"/dev/shm",
		"/run/user/1000",
		"/mnt/xdata/docker/overlay2/abc123/diff/usr/lib",
	}
	for _, p := range skip {
		if !shouldSkipIndexDir(p) {
			t.Errorf("shouldSkipIndexDir(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/home/alice/project", "/mnt/xdata/user/bob/work"} {
		if shouldSkipIndexDir(p) {
			t.Errorf("shouldSkipIndexDir(%q) = true, want false", p)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := string(truncateRunes([]byte("abcdef"), 3)); got != "abc" {
		t.Errorf("truncateRunes ascii = %q, want %q", got, "abc")
	}
	if got := string(truncateRunes([]byte("ab"), 5)); got != "ab" {
		t.Errorf("truncateRunes under limit = %q, want %q", got, "ab")
	}
	// 多字节字符不能从中间劈开。
	got := string(truncateRunes([]byte("你好世界"), 3))
	if got != "你好世" {
		t.Errorf("truncateRunes utf8 = %q, want %q", got, "你好世")
	}
	if !utf8.ValidString(got) {
		t.Errorf("truncateRunes produced invalid UTF-8: %q", got)
	}
	if got := string(truncateRunes(nil, 3)); got != "" {
		t.Errorf("truncateRunes(nil) = %q, want empty", got)
	}
}

// indexLimitTestConfig 让索引走 BM25-only 路径（无 embedding 模型），避免外部调用。
func indexLimitTestConfig(t *testing.T) {
	t.Helper()
	restore := config.GlobalConfigSwap(structs.Config{
		Model: structs.ModelsConfig{
			Models: map[int32]structs.ModelConfig{
				1: {ModelName: "test-llm", ModelID: "test-llm", Type: ""},
			},
		},
	})
	t.Cleanup(restore)
	embedModelCfg = nil
	embedDim = 0
}

func writeTxtFiles(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		name := filepath.Join(dir, fmt.Sprintf("file%03d.txt", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf("file %d content", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRunIndexFileLimit 文件总数达到上限即停止扫描，并如实标记 truncated。
func TestRunIndexFileLimit(t *testing.T) {
	indexLimitTestConfig(t)

	old := maxIndexFiles
	maxIndexFiles = 3
	t.Cleanup(func() { maxIndexFiles = old })

	dir := t.TempDir()
	writeTxtFiles(t, dir, 6)
	t.Cleanup(func() { closeTestDir(dir) })

	var last IndexStatus
	err := RunIndex(context.Background(), dir, func(s IndexStatus) { last = s })
	if err != nil {
		t.Fatalf("RunIndex: %v", err)
	}
	if !last.Truncated {
		t.Errorf("Truncated = false, want true (status=%+v)", last)
	}
	if last.Total != maxIndexFiles {
		t.Errorf("Total = %d, want %d", last.Total, maxIndexFiles)
	}
	if last.Note == "" {
		t.Errorf("Note should explain the truncation, got empty")
	}
}

// TestRunIndexDirEntryLimit 单个目录条目过多时立即终止整个索引。
func TestRunIndexDirEntryLimit(t *testing.T) {
	indexLimitTestConfig(t)

	old := maxDirEntries
	maxDirEntries = 5
	t.Cleanup(func() { maxDirEntries = old })

	dir := t.TempDir()
	writeTxtFiles(t, dir, 8)
	t.Cleanup(func() { closeTestDir(dir) })

	err := RunIndex(context.Background(), dir, nil)
	if !errors.Is(err, ErrTooManyEntries) {
		t.Fatalf("RunIndex error = %v, want ErrTooManyEntries", err)
	}
}

// TestRunIndexRejectsBroadRoot 根目录/家目录在扫描前就被拒绝。
func TestRunIndexRejectsBroadRoot(t *testing.T) {
	indexLimitTestConfig(t)

	var last IndexStatus
	err := RunIndex(context.Background(), "/", func(s IndexStatus) { last = s })
	if err == nil {
		t.Fatal("RunIndex(\"/\") should be rejected")
	}
	if last.Status != "error" || last.Error == "" {
		t.Errorf("expected error status broadcast, got %+v", last)
	}
}
