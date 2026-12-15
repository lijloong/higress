package edge_prefix_cache

import (
	"hash/fnv"
	"strconv"
	"strings"
	"sync"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/log"
)

// Metric names live in the Envoy stats of the plugin scope. The policy only
// records what it can observe: the pick it made, what the cloud reported back,
// and how often the shared index was not usable.
const (
	metricRequests        = "edge_prefix_cache.requests_total"
	metricPredictedBlocks = "edge_prefix_cache.predicted_hit_blocks_total"
	metricActualBlocks    = "edge_prefix_cache.actual_hit_blocks_total"
	metricActualHistogram = "edge_prefix_cache.actual_hit_blocks"
	metricFeedback        = "edge_prefix_cache.feedback_total"
	metricFeedbackMissing = "edge_prefix_cache.feedback_missing_total"
	metricFallback        = "edge_prefix_cache.fallback_total"
	metricTruncatedBlocks = "edge_prefix_cache.index_truncated_blocks_total"
	metricUpstreamFailure = "edge_prefix_cache.upstream_failure_total"
	metricRedisRead       = "edge_prefix_cache.redis_read_total"
	metricRedisFallback   = "edge_prefix_cache.redis_fallback_total"
	metricRedisWrite      = "edge_prefix_cache.redis_write_total"
	metricRedisError      = "edge_prefix_cache.redis_error_total"
	metricSelectedPrefix  = "edge_prefix_cache.selected."
	metricInflightPrefix  = "edge_prefix_cache.inflight."
	maxStatNameLength     = 100
)

var metricFailureOnce sync.Once

// counter, gauge and histogram wrap the proxy-wasm handles. Recording is best
// effort everywhere: a gateway that does not implement the metric host calls,
// or that rejects a name, must never change a routing decision.
type counter struct {
	name string
	id   proxywasm.MetricCounter
	ok   bool
}

func defineCounter(name string) (metric counter) {
	metric.name = name
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Warnf("[edge_prefix_cache] metric %s is unavailable: %v", name, recovered)
			metric = counter{name: name}
		}
	}()
	metric.id = proxywasm.DefineCounterMetric(name)
	metric.ok = true
	return metric
}

func (metric counter) add(delta uint64) {
	if !metric.ok {
		return
	}
	guardMetric(metric.name, func() { metric.id.Increment(delta) })
}

type gauge struct {
	name string
	id   proxywasm.MetricGauge
	ok   bool
}

func defineGauge(name string) (metric gauge) {
	metric.name = name
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Warnf("[edge_prefix_cache] metric %s is unavailable: %v", name, recovered)
			metric = gauge{name: name}
		}
	}()
	metric.id = proxywasm.DefineGaugeMetric(name)
	metric.ok = true
	return metric
}

func (metric gauge) add(delta int64) {
	if !metric.ok {
		return
	}
	guardMetric(metric.name, func() { metric.id.Add(delta) })
}

type histogram struct {
	name string
	id   proxywasm.MetricHistogram
	ok   bool
}

func defineHistogram(name string) (metric histogram) {
	metric.name = name
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Warnf("[edge_prefix_cache] metric %s is unavailable: %v", name, recovered)
			metric = histogram{name: name}
		}
	}()
	metric.id = proxywasm.DefineHistogramMetric(name)
	metric.ok = true
	return metric
}

func (metric histogram) record(value uint64) {
	if !metric.ok {
		return
	}
	guardMetric(metric.name, func() { metric.id.Record(value) })
}

func guardMetric(name string, record func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			metricFailureOnce.Do(func() {
				log.Warnf("[edge_prefix_cache] recording metric %s failed, metrics stay best effort: %v", name, recovered)
			})
		}
	}()
	record()
}

type targetMetrics struct {
	selected counter
	inflight gauge
}

// policyMetrics is the observable side of one policy instance. A nil
// *policyMetrics records nothing, which is what metrics_enabled=false gives.
type policyMetrics struct {
	requests        counter
	predictedBlocks counter
	actualBlocks    counter
	feedback        counter
	feedbackMissing counter
	fallback        counter
	truncatedBlocks counter
	upstreamFailure counter
	redisRead       counter
	redisFallback   counter
	redisWrite      counter
	redisError      counter
	actualHistogram histogram

	mu      sync.Mutex
	targets map[string]*targetMetrics
}

func newPolicyMetrics(enabled bool) *policyMetrics {
	if !enabled {
		return nil
	}
	return &policyMetrics{
		requests:        defineCounter(metricRequests),
		predictedBlocks: defineCounter(metricPredictedBlocks),
		actualBlocks:    defineCounter(metricActualBlocks),
		feedback:        defineCounter(metricFeedback),
		feedbackMissing: defineCounter(metricFeedbackMissing),
		fallback:        defineCounter(metricFallback),
		truncatedBlocks: defineCounter(metricTruncatedBlocks),
		upstreamFailure: defineCounter(metricUpstreamFailure),
		redisRead:       defineCounter(metricRedisRead),
		redisFallback:   defineCounter(metricRedisFallback),
		redisWrite:      defineCounter(metricRedisWrite),
		redisError:      defineCounter(metricRedisError),
		actualHistogram: defineHistogram(metricActualHistogram),
		targets:         map[string]*targetMetrics{},
	}
}

func (metrics *policyMetrics) requestSelected(target string, predictedBlocks int) {
	if metrics == nil {
		return
	}
	if predictedBlocks < 0 {
		predictedBlocks = 0
	}
	metrics.requests.add(1)
	metrics.predictedBlocks.add(uint64(predictedBlocks))
	selected := metrics.target(target)
	selected.selected.add(1)
	selected.inflight.add(1)
}

func (metrics *policyMetrics) requestDone(target string) {
	if metrics == nil {
		return
	}
	metrics.target(target).inflight.add(-1)
}

func (metrics *policyMetrics) feedbackApplied(actualBlocks, truncatedBlocks int) {
	if metrics == nil {
		return
	}
	if actualBlocks < 0 {
		actualBlocks = 0
	}
	if truncatedBlocks < 0 {
		truncatedBlocks = 0
	}
	metrics.feedback.add(1)
	metrics.actualBlocks.add(uint64(actualBlocks))
	metrics.truncatedBlocks.add(uint64(truncatedBlocks))
	metrics.actualHistogram.record(uint64(actualBlocks))
}

func (metrics *policyMetrics) noFeedback() {
	if metrics == nil {
		return
	}
	metrics.feedbackMissing.add(1)
}

func (metrics *policyMetrics) usedFallback() {
	if metrics == nil {
		return
	}
	metrics.fallback.add(1)
}

func (metrics *policyMetrics) targetFailed() {
	if metrics == nil {
		return
	}
	metrics.upstreamFailure.add(1)
}

func (metrics *policyMetrics) redisReadSucceeded() {
	if metrics == nil {
		return
	}
	metrics.redisRead.add(1)
}

func (metrics *policyMetrics) redisReadFailed() {
	if metrics == nil {
		return
	}
	metrics.redisError.add(1)
	metrics.redisFallback.add(1)
}

func (metrics *policyMetrics) redisWriteSucceeded() {
	if metrics == nil {
		return
	}
	metrics.redisWrite.add(1)
}

func (metrics *policyMetrics) redisWriteFailed() {
	if metrics == nil {
		return
	}
	metrics.redisError.add(1)
}

func (metrics *policyMetrics) target(name string) *targetMetrics {
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if existing, ok := metrics.targets[name]; ok {
		return existing
	}
	statName := sanitizeStatName(name)
	created := &targetMetrics{
		selected: defineCounter(metricSelectedPrefix + statName + "_total"),
		inflight: defineGauge(metricInflightPrefix + statName),
	}
	metrics.targets[name] = created
	return created
}

// sanitizeStatName keeps a cluster name or an endpoint address usable as a
// stat name, and keeps a long name from being cut into another one.
func sanitizeStatName(name string) string {
	var builder strings.Builder
	for _, char := range name {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9',
			char == '_', char == '-', char == '.':
			builder.WriteRune(char)
		default:
			builder.WriteRune('_')
		}
	}
	sanitized := builder.String()
	if len(sanitized) <= maxStatNameLength {
		return sanitized
	}
	hasher := fnv.New32a()
	hasher.Write([]byte(name))
	return sanitized[:maxStatNameLength] + "_" + strconv.FormatUint(uint64(hasher.Sum32()), 16)
}
