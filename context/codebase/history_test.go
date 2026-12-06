package codebase

import (
	"context"
	"strings"
	"testing"

	"github.com/cxykevin/alkaid0/mock/openai"
)

func TestHistoryIndexTurnAndSearch(t *testing.T) {
	dim := 8
	dir, _ := setupCodebase(t, dim)
	oldDim := openai.EmbeddingDim.Swap(int64(dim))
	defer openai.EmbeddingDim.Store(oldDim)

	turns := []HistoryTurn{
		{ChatID: 1, UserMsgID: 11, AgentMsgID: 12, CreatedAt: 100,
			Content: historyTestContent("first cronjob question", "answer one")},
		{ChatID: 2, UserMsgID: 21, AgentMsgID: 22, CreatedAt: 200,
			Content: historyTestContent("second cronjob question", "answer two")},
		{ChatID: 3, UserMsgID: 31, AgentMsgID: 32, CreatedAt: 300,
			Content: historyTestContent("third cronjob question", "answer three")},
		{ChatID: 4, UserMsgID: 41, AgentMsgID: 42, CreatedAt: 400,
			Content: historyTestContent("fourth cronjob question", "answer four")},
	}
	for _, turn := range turns {
		changed, err := IndexHistoryTurn(dir, turn)
		if err != nil {
			t.Fatalf("IndexHistoryTurn: %v", err)
		}
		if !changed {
			t.Fatalf("首轮应写入: %+v", turn)
		}
	}

	// 幂等：内容与 agent 消息未变时不重复写入。
	if changed, err := IndexHistoryTurn(dir, turns[0]); err != nil || changed {
		t.Fatalf("重复索引应跳过: changed=%v err=%v", changed, err)
	}

	// 同一 user 消息的 assistant 变化（重新生成）应更新。
	updated := turns[0]
	updated.AgentMsgID = 13
	updated.Content = historyTestContent("first cronjob question", "regenerated answer")
	if changed, err := IndexHistoryTurn(dir, updated); err != nil || !changed {
		t.Fatalf("assistant 变化应更新: changed=%v err=%v", changed, err)
	}

	ctx := context.Background()
	res, err := SearchHistory(ctx, dir, "cronjob", 3, 0, 0)
	if err != nil {
		t.Fatalf("SearchHistory: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("应按 keep=3 返回，got %d: %+v", len(res), res)
	}
	for i := 1; i < len(res); i++ {
		if res[i-1].CreatedAt < res[i].CreatedAt {
			t.Fatalf("应按时间倒序: %+v", res)
		}
	}
	for _, r := range res {
		if !strings.Contains(r.Content, "cronjob") {
			t.Fatalf("结果应包含命中词: %+v", r)
		}
	}

	// 默认排除指定会话。
	res, err = SearchHistory(ctx, dir, "cronjob", 10, 0, 4)
	if err != nil {
		t.Fatalf("SearchHistory exclude: %v", err)
	}
	for _, r := range res {
		if r.ChatID == 4 {
			t.Fatalf("不应返回被排除会话: %+v", r)
		}
	}

	// scope 限定会话。
	res, err = SearchHistory(ctx, dir, "cronjob", 10, 2, 0)
	if err != nil {
		t.Fatalf("SearchHistory scope: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("scope 会话应有命中")
	}
	for _, r := range res {
		if r.ChatID != 2 {
			t.Fatalf("scope 只应返回会话 2: %+v", r)
		}
	}
}

func TestSearchHistoryBM25OnlyWithoutEmbedding(t *testing.T) {
	dir, _ := setupCodebase(t, 4)

	// 模拟无 embedding 模型：仅 BM25 入库。
	cdb, err := getOrCreateDB(dir)
	if err != nil {
		t.Fatalf("getOrCreateDB: %v", err)
	}
	oldModel := cdb.modelID
	cdb.modelID = ""
	defer func() { cdb.modelID = oldModel }()

	turn := HistoryTurn{ChatID: 7, UserMsgID: 71, AgentMsgID: 72, CreatedAt: 500,
		Content: historyTestContent("bm25 only zeta keyword", "ok")}
	if changed, err := IndexHistoryTurn(dir, turn); err != nil || !changed {
		t.Fatalf("BM25-only 写入失败: changed=%v err=%v", changed, err)
	}

	res, err := SearchHistory(context.Background(), dir, "zeta", 3, 0, 0)
	if err != nil {
		t.Fatalf("SearchHistory: %v", err)
	}
	if len(res) != 1 || res[0].ChatID != 7 {
		t.Fatalf("BM25-only 检索应命中: %+v", res)
	}
}

func TestLegacyChatHistoryRemoved(t *testing.T) {
	dir, _ := setupCodebase(t, 4)
	cdb, err := getOrCreateDB(dir)
	if err != nil {
		t.Fatalf("getOrCreateDB: %v", err)
	}

	cdb.mu.Lock()
	_, err = cdb.db.Exec(`INSERT INTO codebase_items (file_path, symbol, tags, full_content, embed_text, embed_hash)
		VALUES ('chathistory/9', '', '["chathistory"]', 'old', 'old', '')`)
	cdb.mu.Unlock()
	if err != nil {
		t.Fatalf("insert legacy item: %v", err)
	}
	if _, err := cdb.db.Exec("DELETE FROM codebase_meta WHERE key=?", legacyChatHistoryMetaKey); err != nil {
		t.Fatalf("reset meta: %v", err)
	}

	if err := cdb.removeLegacyChatHistory(); err != nil {
		t.Fatalf("removeLegacyChatHistory: %v", err)
	}

	var n int
	cdb.mu.RLock()
	err = cdb.db.QueryRow("SELECT COUNT(*) FROM codebase_items WHERE file_path LIKE 'chathistory/%'").Scan(&n)
	cdb.mu.RUnlock()
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("旧 chathistory 条目应被清理，left=%d", n)
	}
}

func historyTestContent(user, assistant string) string {
	return "[User]\n" + user + "\n\n[Assistant]\n" + assistant
}
