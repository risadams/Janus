package openai

import (
	"net/http"
	"testing"
	"time"
)

func TestAChatGPTPlansLimitsAreReadFromTheCodexBackendsHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("x-codex-primary-used-percent", "12.5")
	h.Set("x-codex-primary-window-minutes", "300")
	h.Set("x-codex-primary-reset-at", "1765650000")
	h.Set("x-codex-secondary-used-percent", "100")
	h.Set("x-codex-secondary-window-minutes", "10080")
	q := ChatGPTQuotaFrom(h)
	if q == nil || len(q.Windows) != 2 {
		t.Fatalf("got %+v", q)
	}
	if w := q.Windows["chatgpt.5h"]; w.Utilization != 0.125 || !w.Resets.Equal(time.Unix(1765650000, 0)) || w.Status != "" {
		t.Errorf("five-hour: %+v", w)
	}
	if w := q.Windows["chatgpt.7d"]; w.Utilization != 1 || w.Status != "rejected" || !w.Resets.IsZero() {
		t.Errorf("weekly: %+v", w)
	}
	for _, bad := range []http.Header{
		{},
		{"X-Codex-Primary-Used-Percent": {"12"}},
		{"X-Codex-Primary-Used-Percent": {"lots"}, "X-Codex-Primary-Window-Minutes": {"300"}},
		{"X-Codex-Primary-Used-Percent": {"12"}, "X-Codex-Primary-Window-Minutes": {"0"}},
	} {
		if q := ChatGPTQuotaFrom(bad); q != nil {
			t.Errorf("%v: %+v", bad, q)
		}
	}
	if windowName(90) != "90m" || windowName(120) != "2h" || windowName(2880) != "2d" {
		t.Error("window names")
	}
}
