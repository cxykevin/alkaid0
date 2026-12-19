package loop

import (
	"errors"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/provider/request"
)

func TestRetryBackoff(t *testing.T) {
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, baseBackoff},
		{1, baseBackoff},
		{2, 2 * baseBackoff},
		{3, 4 * baseBackoff},
		{10, 512 * baseBackoff},
	}
	for _, c := range cases {
		if got := retryBackoff(c.attempt); got != c.want {
			t.Fatalf("retryBackoff(%d) = %v, want %v", c.attempt, got, c.want)
		}
	}
	// 极大 attempt 不能溢出成负数（否则会退化成立即重试）。
	if got := retryBackoff(1 << 20); got <= 0 {
		t.Fatalf("retryBackoff must stay positive, got %v", got)
	}
}

func TestIsFatalRetryError(t *testing.T) {
	fatal := []string{
		"API error: 402 Insufficient Balance",
		"quota exceeded for this billing period",
		"账户余额不足",
		"credits exhausted",
		"payment required",
	}
	for _, msg := range fatal {
		if !isFatalRetryError(errors.New(msg)) {
			t.Fatalf("expected fatal: %q", msg)
		}
	}
	nonFatal := []string{
		"HTTP 500",
		"HTTP 429 Too Many Requests",
		"dial tcp: connection refused",
		"unexpected eof",
	}
	for _, msg := range nonFatal {
		if isFatalRetryError(errors.New(msg)) {
			t.Fatalf("did not expect fatal: %q", msg)
		}
	}
	if isFatalRetryError(nil) {
		t.Fatal("nil error must not be fatal")
	}
}

func TestIsRetryableRuntimeError(t *testing.T) {
	retryable := []error{
		request.ErrIncompleteToolCalls,
		errors.New("model declared tool calls but no complete tool call was parsed"),
		errors.New("API error: Upstream stream interrupted before completion."),
		errors.New("failed to read response: unexpected EOF"),
		errors.New("unexpected EOF"),
	}
	for _, err := range retryable {
		if !isRetryableRuntimeError(err) {
			t.Fatalf("expected retryable: %q", err)
		}
	}
	nonRetryable := []error{
		nil,
		errors.New("API error: invalid request schema"),
		errors.New("callback error: boom"),
		errors.New("loop count exceeded 10"),
	}
	for _, err := range nonRetryable {
		if isRetryableRuntimeError(err) {
			t.Fatalf("did not expect retryable: %v", err)
		}
	}
}
