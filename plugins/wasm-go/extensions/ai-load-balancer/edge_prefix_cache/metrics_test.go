package edge_prefix_cache

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestMetricsEnabledByDefaultAndNeverBreakRouting(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	if lb.metrics == nil {
		t.Fatalf("metrics must be on by default")
	}
	// No gateway runs here, so every metric host call fails. Recording must
	// stay a no-op instead of changing or breaking the pick.
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	hits := map[string]int{"dp-a": 3, "dp-b": 0}
	if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-a" {
		t.Fatalf("expected dp-a, got %s", got)
	}
	lb.metrics.requestSelected("dp-a", 3)
	lb.metrics.requestDone("dp-a")
	lb.metrics.feedbackApplied(2, 1)
	lb.metrics.noFeedback()
	lb.metrics.usedFallback()
	lb.metrics.targetFailed()
	lb.metrics.redisReadSucceeded()
	lb.metrics.redisReadFailed()
	lb.metrics.redisWriteSucceeded()
	lb.metrics.redisWriteFailed()
}

func TestMetricsCanBeTurnedOff(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"metrics_enabled":false`))
	if lb.metrics != nil {
		t.Fatalf("metrics_enabled=false must leave the policy without metrics")
	}
	lb.metrics.requestSelected("dp-a", 1)
	lb.metrics.requestDone("dp-a")
	lb.metrics.feedbackApplied(1, 0)
	lb.metrics.noFeedback()
	lb.metrics.usedFallback()
	lb.metrics.targetFailed()
	lb.metrics.redisReadSucceeded()
	lb.metrics.redisReadFailed()
	lb.metrics.redisWriteSucceeded()
	lb.metrics.redisWriteFailed()
}

func TestParseConfigWarnInterval(t *testing.T) {
	if lb := newTestPolicy(t, twoClusters("")); lb.WarnIntervalMs != DefaultWarnIntervalMs {
		t.Fatalf("unexpected default warn interval %d", lb.WarnIntervalMs)
	}
	if lb := newTestPolicy(t, twoClusters(`,"warn_interval_ms":0`)); lb.WarnIntervalMs != 0 {
		t.Fatalf("unexpected warn interval %d", lb.WarnIntervalMs)
	}
	if _, err := NewEdgePrefixCacheLoadBalancer(gjson.Parse(twoClusters(`,"warn_interval_ms":-1`))); err == nil {
		t.Fatalf("expected a negative warn interval to be rejected")
	}
}

func TestWarnThrottledKeepsOneLinePerInterval(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"warn_interval_ms":60000`))
	lb.warnThrottled("kind", "first")
	first := lb.lastWarn["kind"]
	if first == 0 {
		t.Fatalf("the first occurrence must be logged")
	}
	lb.warnThrottled("kind", "second")
	if lb.lastWarn["kind"] != first {
		t.Fatalf("a repeated occurrence inside the interval must stay silent")
	}
	lb.WarnIntervalMs = 0
	lb.warnThrottled("kind", "third")
	if lb.lastWarn["kind"] < first {
		t.Fatalf("a zero interval must log every occurrence")
	}
}

func TestSanitizeStatName(t *testing.T) {
	cases := map[string]string{
		"76.76.26.18:9333": "76.76.26.18_9333",
		"outbound|8100||cloud-0-dp-0.internal.static": "outbound_8100__cloud-0-dp-0.internal.static",
		"dp-a": "dp-a",
	}
	for name, want := range cases {
		if got := sanitizeStatName(name); got != want {
			t.Fatalf("sanitizeStatName(%q) = %q, want %q", name, got, want)
		}
	}

	long := strings.Repeat("a", 150) + "x"
	other := strings.Repeat("a", 150) + "y"
	first, second := sanitizeStatName(long), sanitizeStatName(other)
	if len(first) > maxStatNameLength+9 || first == second {
		t.Fatalf("a truncated name must stay bounded and distinct, got %q and %q", first, second)
	}
}
