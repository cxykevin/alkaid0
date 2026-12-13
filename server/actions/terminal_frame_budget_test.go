package actions

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func makeTerminalInfos(n, contentSize int) []SessionTerminalInfo {
	items := make([]SessionTerminalInfo, n)
	for i := range items {
		items[i] = SessionTerminalInfo{
			TerminalID: fmt.Sprintf("t%d", i),
			SessionID:  "sess_1",
			Kind:       "run",
			Status:     "finished",
			Content:    strings.Repeat("x", contentSize),
		}
	}
	return items
}

// TestCapTerminalInfosKeepsNewestAndCapsContent 验证条目上限保留最新的一部分
// （调用方按时间升序排序，应取末尾），并保留全部元数据。
func TestCapTerminalInfosKeepsNewestAndCapsContent(t *testing.T) {
	out := capTerminalInfos(makeTerminalInfos(5, 10), 3, terminalListContentLimit)
	if len(out) != 3 {
		t.Fatalf("len = %d，期望 3", len(out))
	}
	for i, item := range out {
		if want := fmt.Sprintf("t%d", i+2); item.TerminalID != want {
			t.Errorf("out[%d].TerminalID = %q，期望 %q", i, item.TerminalID, want)
		}
		if len(item.Content) != 10 {
			t.Errorf("out[%d] 内容被意外裁剪: %d 字节", i, len(item.Content))
		}
	}
}

// TestCapTerminalContentBudgetCapsTotalContent 验证内容总量按剩余预算截断，
// 装不下的条目只保留元数据。
func TestCapTerminalContentBudgetCapsTotalContent(t *testing.T) {
	out := capTerminalContentBudget(makeTerminalInfos(3, 10), 20)
	if len(out) != 3 {
		t.Fatalf("元数据必须全部保留，len = %d", len(out))
	}
	if len(out[0].Content) != 10 || len(out[1].Content) != 10 {
		t.Errorf("前两条应完整: %d, %d", len(out[0].Content), len(out[1].Content))
	}
	if out[2].Content != "" {
		t.Errorf("预算耗尽后应只剩元数据，得到 %d 字节", len(out[2].Content))
	}
}

// TestCapTerminalContentBudgetCapsSingleOversizedItem 验证单条超大内容也会被
// 截断到单帧预算内（截断保留尾部）。
func TestCapTerminalContentBudgetCapsSingleOversizedItem(t *testing.T) {
	out := capTerminalContentBudget([]SessionTerminalInfo{{
		TerminalID: "t0",
		Content:    strings.Repeat("y", 5<<20),
	}}, terminalFrameContentLimit)
	if len(out) != 1 {
		t.Fatalf("len = %d", len(out))
	}
	if len(out[0].Content) > terminalFrameContentLimit {
		t.Fatalf("内容 %d 字节，超过单帧预算 %d", len(out[0].Content), terminalFrameContentLimit)
	}
	if !strings.HasPrefix(out[0].Content, terminalTruncatedPrefix) {
		t.Error("截断应带 terminalTruncatedPrefix 前缀并保留尾部")
	}
	if !strings.HasSuffix(out[0].Content, "yyyy") {
		t.Error("截断应保留尾部内容")
	}
}

// TestCapTerminalContentBudgetKeepsFrameUnderClientLimit 验证活动终端帧在裁剪后
// 仍远低于客户端 4 MiB 读上限（元数据开销也要算进去）。
func TestCapTerminalContentBudgetKeepsFrameUnderClientLimit(t *testing.T) {
	const clientReadLimit = 4 << 20
	out := capTerminalContentBudget(makeTerminalInfos(40, 100<<10), terminalFrameContentLimit)
	if len(out) != 40 {
		t.Fatalf("元数据必须全部保留，len = %d", len(out))
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if len(raw) >= clientReadLimit {
		t.Fatalf("帧 %d 字节，超过客户端读上限 %d", len(raw), clientReadLimit)
	}
}

// TestCapTerminalInfosCapsTotalContent 验证一次返回的终端内容总量不超过
// terminalListContentLimit（20 MiB）。
func TestCapTerminalInfosCapsTotalContent(t *testing.T) {
	out := capTerminalInfos(makeTerminalInfos(25, 1<<20), terminalListMaxCount, terminalListContentLimit)
	if len(out) != 25 {
		t.Fatalf("条目上限内应保留全部元数据，len = %d", len(out))
	}
	total := 0
	for _, item := range out {
		total += len(item.Content)
	}
	if total > terminalListContentLimit {
		t.Fatalf("内容总量 %d 字节，超过上限 %d", total, terminalListContentLimit)
	}
	if out[19].Content == "" {
		t.Error("20 MiB 预算内的条目应保留内容")
	}
	if out[20].Content != "" {
		t.Errorf("超出 20 MiB 后应只剩元数据，得到 %d 字节", len(out[20].Content))
	}
}

// TestCapTerminalInfosCapsCount 验证单次最多 1000 个终端（保留最新的 1000 个）。
func TestCapTerminalInfosCapsCount(t *testing.T) {
	out := capTerminalInfos(makeTerminalInfos(terminalListMaxCount+5, 1), terminalListMaxCount, terminalListContentLimit)
	if len(out) != terminalListMaxCount {
		t.Fatalf("len = %d，期望 %d", len(out), terminalListMaxCount)
	}
	if got, want := out[0].TerminalID, fmt.Sprintf("t%d", 5); got != want {
		t.Errorf("首个 TerminalID = %q，期望最新的 %q", got, want)
	}
}
