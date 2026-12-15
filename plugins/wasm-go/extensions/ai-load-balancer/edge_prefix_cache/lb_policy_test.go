package edge_prefix_cache

import (
	"testing"

	"github.com/tidwall/gjson"
)

func newTestPolicy(t *testing.T, config string) *EdgePrefixCacheLoadBalancer {
	t.Helper()
	lb, err := NewEdgePrefixCacheLoadBalancer(gjson.Parse(config))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	return lb
}

func twoClusters(extra string) string {
	return `{"clusters":[{"cluster":"dp-a"},{"cluster":"dp-b"}]` + extra + `}`
}

func TestParseConfigDefaults(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(""))
	if lb.ClusterHeader != DefaultClusterHeader {
		t.Fatalf("unexpected cluster header %q", lb.ClusterHeader)
	}
	if len(lb.Clusters) != 2 || lb.Clusters[0] != "dp-a" || lb.Clusters[1] != "dp-b" {
		t.Fatalf("unexpected clusters %v", lb.Clusters)
	}
	if !lb.accepts(protocolV1) || lb.accepts(protocolV2) || lb.accepts("") {
		t.Fatalf("unexpected default protocol acceptance")
	}
	if lb.ExploreRatio != DefaultExploreRatio || lb.RateLimit != DefaultRateLimit {
		t.Fatalf("unexpected defaults: %+v", lb)
	}
	if lb.Fallback != FallbackPrefixHash {
		t.Fatalf("expected prefix_hash as the default fallback, got %q", lb.Fallback)
	}
	if lb.LoadGuardDelta != DefaultLoadGuardDelta || lb.LoadGuardDelta >= 0 {
		t.Fatalf("expected the load guard to be disabled by default, got %d", lb.LoadGuardDelta)
	}
}

func TestParseConfigRejects(t *testing.T) {
	cases := map[string]string{
		"missing clusters":   `{}`,
		"empty clusters":     `{"clusters":[]}`,
		"empty cluster name": `{"clusters":[{"cluster":""}]}`,
		"bad ratio":          twoClusters(`,"explore_ratio":1.5`),
		"negative gap":       twoClusters(`,"min_hit_gap_blocks":-1`),
		"zero frame budget":  twoClusters(`,"max_first_frame_bytes":0`),
		"unknown fallback":   twoClusters(`,"fallback":"random"`),
	}
	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewEdgePrefixCacheLoadBalancer(gjson.Parse(config)); err == nil {
				t.Fatalf("expected an error")
			}
		})
	}
}

func TestParseConfigAcceptsMultimodalProtocol(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"accepted_protocols":["`+protocolV2+`"]`))
	if lb.accepts(protocolV1) || !lb.accepts(protocolV2) {
		t.Fatalf("unexpected protocol acceptance")
	}
}

func TestParseConfigRewritePath(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"rewrite_path":"/v1/chat/completions"`))
	if lb.RewritePath != "/v1/chat/completions" {
		t.Fatalf("unexpected rewrite path %q", lb.RewritePath)
	}
	if _, err := NewEdgePrefixCacheLoadBalancer(gjson.Parse(twoClusters(`,"rewrite_path":"v1/chat/completions"`))); err == nil {
		t.Fatalf("expected a rewrite path without a leading slash to be rejected")
	}
}

func TestParseEndpointConfig(t *testing.T) {
	configured, err := NewEdgePrefixCacheEndpointLoadBalancer(gjson.Parse(`{"endpoints":["10.0.0.1:9333","10.0.0.1:9433"]}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if !configured.EndpointMode || len(configured.Clusters) != 2 || configured.Clusters[1] != "10.0.0.1:9433" {
		t.Fatalf("unexpected endpoint policy: %+v", configured)
	}

	discovered, err := NewEdgePrefixCacheEndpointLoadBalancer(gjson.Parse(`{}`))
	if err != nil {
		t.Fatalf("endpoints should be optional in endpoint mode: %v", err)
	}
	if !discovered.EndpointMode || len(discovered.Clusters) != 0 {
		t.Fatalf("unexpected discovery policy: %+v", discovered)
	}

	if _, err := NewEdgePrefixCacheEndpointLoadBalancer(gjson.Parse(`{"endpoints":[]}`)); err != nil {
		t.Fatalf("an empty endpoint list should mean discovery, got %v", err)
	}
	if _, err := NewEdgePrefixCacheEndpointLoadBalancer(gjson.Parse(`{"endpoints":[""]}`)); err == nil {
		t.Fatalf("expected an error for an empty endpoint address")
	}
}

func TestParseEndpointConfigAllowsUnknownEndpoints(t *testing.T) {
	lb, err := NewEdgePrefixCacheEndpointLoadBalancer(gjson.Parse(`{"endpoints":["10.0.0.1:9333","10.0.0.1:9433"],"allow_unknown_endpoints":true}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if !lb.AllowUnknownEndpoints {
		t.Fatalf("expected unknown endpoints to be allowed")
	}
	candidates := lb.requestCandidates()
	if len(candidates) != 2 || candidates[0] != "10.0.0.1:9333" || candidates[1] != "10.0.0.1:9433" {
		t.Fatalf("expected the configured endpoints without host filtering, got %v", candidates)
	}
}

func TestParseConfigDebugLogCandidates(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"debug_log_candidates":true`))
	if !lb.DebugLogCandidates {
		t.Fatalf("expected candidate logging to be enabled")
	}
	if newTestPolicy(t, twoClusters("")).DebugLogCandidates {
		t.Fatalf("expected candidate logging to be disabled by default")
	}
}

func TestSelectClusterPrefersLongestPrefix(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	digests := chain(1, 2, 3, 4)
	lb.index.confirm("dp-a", "qwen", 4, digests, 3, 100)
	lb.index.confirm("dp-b", "qwen", 4, digests, 1, 100)

	parsed := manifest{model: "qwen", blockSize: 4, full: digests}
	hits := map[string]int{
		"dp-a": lb.index.matched("dp-a", "qwen", 4, digests),
		"dp-b": lb.index.matched("dp-b", "qwen", 4, digests),
	}
	if hits["dp-a"] != 3 || hits["dp-b"] != 1 {
		t.Fatalf("unexpected hits %v", hits)
	}
	if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-a" {
		t.Fatalf("expected dp-a, got %s", got)
	}
}

func TestSelectClusterNearTieUsesPrefixHash(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	digests := chain(1, 2, 3, 4)
	lb.index.confirm("dp-a", "qwen", 4, digests, 3, 100)
	lb.index.confirm("dp-b", "qwen", 4, digests, 2, 100)

	parsed := manifest{model: "qwen", blockSize: 4, full: digests}
	hits := map[string]int{"dp-a": 3, "dp-b": 2}
	first := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"})
	for i := 0; i < 20; i++ {
		if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != first {
			t.Fatalf("the prefix hash pick must be stable, got %s then %s", first, got)
		}
	}
}

func TestSelectClusterKeepsCandidateAtFullShare(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	hits := map[string]int{"dp-a": 0, "dp-b": 0}
	candidates := []string{"dp-a", "dp-b"}

	first := lb.selectCluster(parsed, hits, candidates)
	lb.total[first]++
	if got := lb.selectCluster(parsed, hits, candidates); got != first {
		t.Fatalf("a candidate that served every request so far must stay eligible, got %s instead of %s", got, first)
	}
}

func TestSelectClusterRateLimitExcludesOverShare(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0,"rate_limit":0.5`))
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	hits := map[string]int{"dp-a": 0, "dp-b": 0}
	lb.total["dp-a"] = 3

	if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-b" {
		t.Fatalf("expected the candidate below the share limit, got %s", got)
	}
}

func TestSelectClusterLoadGuard(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0,"load_guard_delta":1`))
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	hits := map[string]int{"dp-a": 0, "dp-b": 0}
	candidates := []string{"dp-a", "dp-b"}

	picked := lb.selectCluster(parsed, hits, candidates)
	lb.inflight[picked] = 5
	if got := lb.selectCluster(parsed, hits, candidates); got == picked {
		t.Fatalf("expected the load guard to step aside, still picked %s", got)
	}

	lb.LoadGuardDelta = -1
	if got := lb.selectCluster(parsed, hits, candidates); got != picked {
		t.Fatalf("expected the hash pick with the guard disabled, got %s", got)
	}
}

func TestSelectClusterLeastInflightFallback(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0,"fallback":"least_inflight"`))
	if lb.Fallback != FallbackLeastInflight {
		t.Fatalf("unexpected fallback %q", lb.Fallback)
	}
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	hits := map[string]int{"dp-a": 0, "dp-b": 0}
	lb.inflight["dp-b"] = 3

	for i := 0; i < 20; i++ {
		if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-a" {
			t.Fatalf("expected the least busy candidate, got %s", got)
		}
	}
}

func TestSelectClusterExploresUnknownCandidates(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":1`))
	digests := chain(1, 2, 3)
	lb.index.confirm("dp-a", "qwen", 4, digests, 3, 100)
	parsed := manifest{model: "qwen", blockSize: 4, full: digests}
	hits := map[string]int{"dp-a": 3, "dp-b": 0}

	if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-b" {
		t.Fatalf("expected the unobserved candidate, got %s", got)
	}
}

func TestSelectClusterSkipsCandidatesInCooldown(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	digests := chain(1, 2, 3)
	lb.index.confirm("dp-a", "qwen", 4, digests, 3, 100)
	lb.markFailure("dp-a")
	parsed := manifest{model: "qwen", blockSize: 4, full: digests}
	hits := map[string]int{"dp-a": 3, "dp-b": 0}

	if got := lb.selectCluster(parsed, hits, []string{"dp-a", "dp-b"}); got != "dp-b" {
		t.Fatalf("expected the candidate outside cooldown, got %s", got)
	}
}

func TestParseNonNegativeInt(t *testing.T) {
	valid := map[string]int{"0": 0, "12": 12, "007": 7}
	for raw, want := range valid {
		got, ok := parseNonNegativeInt(raw)
		if !ok || got != want {
			t.Fatalf("parseNonNegativeInt(%q) = %d, %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"", "-1", "+1", " 1", "1 ", "1_0", "1.5", "abc", "１２"} {
		if _, ok := parseNonNegativeInt(raw); ok {
			t.Fatalf("expected %q to be rejected", raw)
		}
	}
}

func TestIsSuccessStatus(t *testing.T) {
	if !isSuccessStatus("200") || !isSuccessStatus("204") {
		t.Fatalf("expected 2xx to be successful")
	}
	for _, status := range []string{"", "400", "503", "abc"} {
		if isSuccessStatus(status) {
			t.Fatalf("expected %q to be unsuccessful", status)
		}
	}
}

func TestSseDataPayload(t *testing.T) {
	payload, ok := sseDataPayload("data: {\"a\":1}\n")
	if !ok || payload != `{"a":1}` {
		t.Fatalf("unexpected payload %q, %v", payload, ok)
	}
	if _, ok := sseDataPayload("data: [DONE]"); ok {
		t.Fatalf("expected [DONE] to be skipped")
	}
	if _, ok := sseDataPayload(": edge-cloud-usage-pending"); ok {
		t.Fatalf("expected comments to be skipped")
	}
}

func TestParseControlMessage(t *testing.T) {
	message, ok := parseControlMessage(`{"type":"edge_cloud_probe","request_id":"req-1","hit_blocks":3}`)
	if !ok || message.hitBlocks != 3 || message.requestID != "req-1" {
		t.Fatalf("unexpected message %+v, %v", message, ok)
	}
	for _, content := range []string{"", "plain text", `{"type":"other","hit_blocks":1}`, `{"type":"edge_cloud_probe"}`} {
		if _, ok := parseControlMessage(content); ok {
			t.Fatalf("expected %q to be rejected", content)
		}
	}
}
