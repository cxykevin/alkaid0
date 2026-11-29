package trace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cxykevin/alkaid0/storage/structs"
)

// TestReadAlkaid0Scratch 验证 read 能读 <workspace>/.alkaid0/temp（以及别名 temps），
// 而 .alkaid0 下的其它内容仍然不可读。
//
// 背景：沙盒策略里 .alkaid0/temp 是登记为可读写的临时目录，AI 在 run 里写得进去；
// read 若仍按"整个 .alkaid0 受保护"拒绝，AI 就无法取回自己的中间产物。
func TestReadAlkaid0Scratch(t *testing.T) {
	db := setupTestDB(t)
	ws := t.TempDir()
	for _, dir := range []string{"temp", "temps"} {
		if err := os.MkdirAll(filepath.Join(ws, ".alkaid0", dir), 0o755); err != nil {
			t.Fatalf("prepare .alkaid0/%s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".alkaid0", dir, "note.txt"), []byte("scratch body"), 0o644); err != nil {
			t.Fatalf("write note.txt: %v", err)
		}
	}
	session := &structs.Chats{ID: 9, Root: ws, DB: db}

	for _, rel := range []string{".alkaid0/temp/note.txt", ".alkaid0/temps/note.txt"} {
		if result := readToolResult(t, session, rel); !resultSuccess(t, result) {
			t.Errorf("read %q 应成功，实际结果: %v", rel, result)
		}
	}

	// .alkaid0 下的普通文件继续受保护
	secret := filepath.Join(ws, ".alkaid0", "MEMORY.md")
	if err := os.WriteFile(secret, []byte("secret body"), 0o644); err != nil {
		t.Fatalf("write MEMORY.md: %v", err)
	}
	rel := ".alkaid0/MEMORY.md"
	if result := readToolResult(t, session, rel); resultSuccess(t, result) {
		t.Errorf("read %q 应被拒绝，但它成功了", rel)
	}
	if n := countTraces(t, session, rel); n != 0 {
		t.Errorf(".alkaid0 下的普通文件不应进入 trace list（剩余 %d 行）", n)
	}
}
