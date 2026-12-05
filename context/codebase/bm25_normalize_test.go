package codebase

import "testing"

// TestBM25RetentionScoreDirection FTS5 的 bm25() 是负分（越负越相关），
// 配置 BM25RetentionScore 是正数「最低相关度」；阈值必须按 -threshold 比较。
func TestBM25RetentionScoreDirection(t *testing.T) {
	cases := []struct {
		score     float64
		retention float64
		want      bool
	}{
		{-6.0, 2.5, true},  // 相关度 6 >= 2.5
		{-3.0, 2.5, true},  // 相关度 3 >= 2.5
		{-2.4, 2.5, false}, // 相关度 2.4 < 2.5
		{-1.0, 2.5, false},
		{0.0, 2.5, false},
		{1.0, 2.5, false}, // 异常正分不保留
		{-0.1, 0, true},   // 0 = 不限制
		{0.0, 0, true},
	}
	for _, c := range cases {
		if got := bm25Retained(c.score, c.retention); got != c.want {
			t.Errorf("bm25Retained(%v, %v) = %v, want %v", c.score, c.retention, got, c.want)
		}
	}
}

// TestNormalizedBM25NegativeScores 原始负分必须映射成「越小越相关」的代价，
// 否则混合排序会把最相关的结果排到最后。
func TestNormalizedBM25NegativeScores(t *testing.T) {
	const minScore = -6.0
	cases := []struct {
		score float64
		want  float64
	}{
		{-6.0, 0.0},           // 本批最相关
		{-3.0, 0.5},           // 中间
		{-1.0, 1.0 - 1.0/6.0}, // 接近最差
		{0.0, 1.0},            // 无相关度
		{1.0, 1.0},            // 异常正分按最差
	}
	for _, c := range cases {
		if got := normalizedBM25(c.score, minScore); got != c.want {
			t.Errorf("normalizedBM25(%v, %v) = %v, want %v", c.score, minScore, got, c.want)
		}
	}
	if got := normalizedBM25(-6, 0); got != 1 {
		t.Errorf("invalid minScore should map to worst, got %v", got)
	}
}

// TestNormalizedBM25Ordering 相关度更高的原始负分应得到更小的融合代价。
func TestNormalizedBM25Ordering(t *testing.T) {
	minScore := -10.0
	best := normalizedBM25(-10, minScore)
	mid := normalizedBM25(-5, minScore)
	worst := normalizedBM25(-1, minScore)
	if !(best < mid && mid < worst) {
		t.Fatalf("normalized order wrong: best=%v mid=%v worst=%v", best, mid, worst)
	}
}
