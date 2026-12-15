package edge_prefix_cache

import (
	"errors"
	"hash/fnv"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	DefaultClusterHeader     = "x-higress-target-cluster"
	DefaultCapacityBlocks    = 31250
	DefaultRateLimit         = 1.0
	DefaultFailureCooldownMs = 30000
	DefaultMinHitGapBlocks   = 1
	DefaultMinHitGapRatio    = 0.05
	// Exploration deliberately breaks prefix stability, so it is off by
	// default; the prefix hash fallback already gives every cloud traffic.
	DefaultExploreRatio        = 0
	DefaultCorrectMinGapBlocks = 2
	DefaultCorrectMinGapRatio  = 0.1
	DefaultMaxFirstFrameBytes  = 65536
	FallbackLeastInflight      = "least_inflight"
	FallbackPrefixHash         = "prefix_hash"
	// A negative delta disables the guard, which is the default: the prefix
	// hash pick stays stable even when that cloud is busier.
	DefaultLoadGuardDelta = -1
	// Repeated warnings are throttled so a persistent condition shows up as a
	// steady signal instead of a log flood; the counters still move every time.
	DefaultWarnIntervalMs = 10000

	ctxRequestStart  = "request_start"
	ctxEdgeCloud     = "edge_cloud"
	ctxRequestID     = "request_id"
	ctxSelected      = "selected_cluster"
	ctxModel         = "model"
	ctxBlockSize     = "block_size"
	ctxDigests       = "digests"
	ctxPredicted     = "predicted_hit_blocks"
	ctxStatus        = "status"
	ctxFeedbackDone  = "feedback_done"
	ctxFrameBuffer   = "startup_frame_buffer"
	ctxFrameContent  = "startup_frame_content"
	ctxRedisWrite    = "redis_write"
	controlMsgType   = "edge_cloud_probe"
	headerStatusCode = ":status"
)

// EdgePrefixCacheLoadBalancer picks the cloud DP whose prefix cache is
// expected to hold the longest leading block chain of the request, then
// corrects that expectation with the hit count the cloud reports back.
//
// The index is built only from feedback the gateway observed on requests it
// routed, so the prediction is an upper bound that can run stale; a wrong pick
// costs prefill time, never correctness.
type EdgePrefixCacheLoadBalancer struct {
	ClusterHeader string
	Clusters      []string
	// EndpointMode selects one endpoint of the routed service through
	// SetUpstreamOverrideHost instead of picking a cluster through the header.
	EndpointMode        bool
	MinHitGapBlocks     int
	MinHitGapRatio      float64
	ExploreRatio        float64
	RateLimit           float64
	FailureCooldownMs   int64
	CorrectMinGapBlocks int
	CorrectMinGapRatio  float64
	MaxFirstFrameBytes  int
	RewritePath         string
	// Fallback picks among candidates that are indistinguishable by prefix
	// hits: prefix_hash (default) or least_inflight.
	Fallback string
	// LoadGuardDelta lets the prefix hash pick step aside when that
	// candidate carries more than this many requests in flight than the
	// least busy one. A negative value disables the guard.
	LoadGuardDelta int
	// AllowUnknownEndpoints uses explicitly configured endpoints even when
	// Envoy does not list them for the routed service. The router then looks
	// the address up in the cluster and rejects it with upstream_host_not_found
	// when it is not a member, so this stays opt-in.
	AllowUnknownEndpoints bool
	// DebugLogCandidates raises the selection and feedback lines to warning
	// level, so they show up on a gateway that logs at warning.
	DebugLogCandidates bool

	index             *prefixIndex
	redis             *redisIndex
	metrics           *policyMetrics
	acceptedProtocols map[string]struct{}

	mu            sync.Mutex
	inflight      map[string]int
	total         map[string]int
	cooldownUntil map[string]int64
	lastWarn      map[string]int64
	// WarnIntervalMs is the minimum distance between two warnings of the same
	// kind; zero logs every occurrence.
	WarnIntervalMs int64
}

func NewEdgePrefixCacheLoadBalancer(json gjson.Result) (*EdgePrefixCacheLoadBalancer, error) {
	return newEdgePrefixCacheLoadBalancer(json, false)
}

// NewEdgePrefixCacheEndpointLoadBalancer routes between the endpoints of the
// service the route points to. lb_config.endpoints is optional: when it is
// empty the healthy endpoints Envoy currently knows for the service are used.
func NewEdgePrefixCacheEndpointLoadBalancer(json gjson.Result) (*EdgePrefixCacheLoadBalancer, error) {
	return newEdgePrefixCacheLoadBalancer(json, true)
}

func newEdgePrefixCacheLoadBalancer(json gjson.Result, endpointMode bool) (*EdgePrefixCacheLoadBalancer, error) {
	lb := &EdgePrefixCacheLoadBalancer{
		ClusterHeader:       DefaultClusterHeader,
		EndpointMode:        endpointMode,
		MinHitGapBlocks:     DefaultMinHitGapBlocks,
		MinHitGapRatio:      DefaultMinHitGapRatio,
		ExploreRatio:        DefaultExploreRatio,
		RateLimit:           DefaultRateLimit,
		FailureCooldownMs:   DefaultFailureCooldownMs,
		CorrectMinGapBlocks: DefaultCorrectMinGapBlocks,
		CorrectMinGapRatio:  DefaultCorrectMinGapRatio,
		MaxFirstFrameBytes:  DefaultMaxFirstFrameBytes,
		Fallback:            FallbackPrefixHash,
		LoadGuardDelta:      DefaultLoadGuardDelta,
		index:               newPrefixIndex(DefaultCapacityBlocks),
		acceptedProtocols:   map[string]struct{}{},
		inflight:            map[string]int{},
		total:               map[string]int{},
		cooldownUntil:       map[string]int64{},
		lastWarn:            map[string]int64{},
		WarnIntervalMs:      DefaultWarnIntervalMs,
	}

	if header := json.Get("cluster_header").String(); header != "" {
		lb.ClusterHeader = header
	}

	candidates := json.Get("clusters")
	if endpointMode {
		candidates = json.Get("endpoints")
	}
	if candidates.Exists() && candidates.IsArray() && len(candidates.Array()) > 0 {
		for _, entry := range candidates.Array() {
			name := entry.Get("cluster").String()
			if endpointMode {
				name = entry.String()
			}
			if name == "" {
				if endpointMode {
					return nil, errors.New("each endpoint must be a non-empty host:port string")
				}
				return nil, errors.New("each cluster entry must have a non-empty cluster field")
			}
			capacity := int(entry.Get("capacity_blocks").Int())
			if capacity <= 0 {
				capacity = DefaultCapacityBlocks
			}
			lb.Clusters = append(lb.Clusters, name)
			lb.index.setCapacity(name, capacity)
		}
	} else if !endpointMode {
		return nil, errors.New("clusters is required and must be a non-empty array")
	}
	// Endpoint mode may run without configured endpoints, discovering the
	// healthy addresses of the routed service instead, so the rest of the
	// configuration must still be parsed.

	protocols := json.Get("accepted_protocols")
	if protocols.Exists() && protocols.IsArray() && len(protocols.Array()) > 0 {
		for _, protocol := range protocols.Array() {
			value := protocol.String()
			if value == "" {
				return nil, errors.New("accepted_protocols must not contain empty values")
			}
			lb.acceptedProtocols[value] = struct{}{}
		}
	} else {
		lb.acceptedProtocols[protocolV1] = struct{}{}
	}

	if err := setRatio(json, "min_hit_gap_ratio", &lb.MinHitGapRatio); err != nil {
		return nil, err
	}
	if err := setRatio(json, "explore_ratio", &lb.ExploreRatio); err != nil {
		return nil, err
	}
	if err := setRatio(json, "rate_limit", &lb.RateLimit); err != nil {
		return nil, err
	}
	if err := setRatio(json, "correct_min_gap_ratio", &lb.CorrectMinGapRatio); err != nil {
		return nil, err
	}
	if value := json.Get("min_hit_gap_blocks"); value.Exists() {
		if value.Int() < 0 {
			return nil, errors.New("min_hit_gap_blocks must not be negative")
		}
		lb.MinHitGapBlocks = int(value.Int())
	}
	if value := json.Get("correct_min_gap_blocks"); value.Exists() {
		if value.Int() < 1 {
			return nil, errors.New("correct_min_gap_blocks must be at least 1")
		}
		lb.CorrectMinGapBlocks = int(value.Int())
	}
	if value := json.Get("failure_cooldown_ms"); value.Exists() {
		if value.Int() < 0 {
			return nil, errors.New("failure_cooldown_ms must not be negative")
		}
		lb.FailureCooldownMs = value.Int()
	}
	if value := json.Get("max_first_frame_bytes"); value.Exists() {
		if value.Int() < 1 {
			return nil, errors.New("max_first_frame_bytes must be positive")
		}
		lb.MaxFirstFrameBytes = int(value.Int())
	}
	// The cloud listener only serves POST /v1/chat/completions. The rewrite is
	// applied in the body phase on purpose: changing :path while the headers
	// are still being iterated makes Envoy reselect the route, and the
	// rewritten path no longer matches the route the request came in on.
	if value := json.Get("rewrite_path").String(); value != "" {
		if !strings.HasPrefix(value, "/") {
			return nil, errors.New("rewrite_path must start with /")
		}
		lb.RewritePath = value
	}
	lb.AllowUnknownEndpoints = json.Get("allow_unknown_endpoints").Bool()
	if value := json.Get("load_guard_delta"); value.Exists() {
		lb.LoadGuardDelta = int(value.Int())
	}
	if value := json.Get("fallback").String(); value != "" {
		if value != FallbackLeastInflight && value != FallbackPrefixHash {
			return nil, errors.New("fallback must be least_inflight or prefix_hash")
		}
		lb.Fallback = value
	}
	lb.DebugLogCandidates = json.Get("debug_log_candidates").Bool()
	if value := json.Get("warn_interval_ms"); value.Exists() {
		if value.Int() < 0 {
			return nil, errors.New("warn_interval_ms must not be negative")
		}
		lb.WarnIntervalMs = value.Int()
	}
	// Metrics are on unless they are turned off: an unrecorded decision is
	// invisible, and recording never changes the pick.
	metricsEnabled := true
	if value := json.Get("metrics_enabled"); value.Exists() {
		metricsEnabled = value.Bool()
	}
	lb.metrics = newPolicyMetrics(metricsEnabled)
	redis, err := newRedisIndex(json)
	if err != nil {
		return nil, err
	}
	lb.redis = redis
	return lb, nil
}

func setRatio(json gjson.Result, name string, target *float64) error {
	value := json.Get(name)
	if !value.Exists() {
		return nil
	}
	ratio := value.Float()
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 || ratio > 1 {
		return errors.New(name + " must be within [0, 1]")
	}
	*target = ratio
	return nil
}

func (lb *EdgePrefixCacheLoadBalancer) accepts(protocol string) bool {
	if protocol == "" {
		return false
	}
	_, ok := lb.acceptedProtocols[protocol]
	return ok
}

// HandleHttpRequestHeaders stops header iteration for edge-cloud requests in
// both modes: the digest chain lives in the body, so the router must resolve
// the upstream only after the body refined the pick. In cluster mode a load
// based pick is written first, because a cluster_header route has no upstream
// without the header.
func (lb *EdgePrefixCacheLoadBalancer) HandleHttpRequestHeaders(ctx wrapper.HttpContext) types.Action {
	ctx.SetContext(ctxRequestStart, time.Now().UnixMilli())
	protocol, _ := proxywasm.GetHttpRequestHeader(headerProtocol)
	edgeCloud := lb.accepts(protocol)
	ctx.SetContext(ctxEdgeCloud, edgeCloud)
	if lb.DebugLogCandidates {
		path, _ := proxywasm.GetHttpRequestHeader(":path")
		mode := "cluster"
		if lb.EndpointMode {
			mode = "endpoint"
		}
		log.Warnf("[edge_prefix_cache] request path=%q protocol=%q edge_cloud=%v mode=%s rewrite_path=%q candidates=%d",
			path, protocol, edgeCloud, mode, lb.RewritePath, len(lb.Clusters))
	}
	if requestID, err := proxywasm.GetHttpRequestHeader(headerRequestID); err == nil {
		ctx.SetContext(ctxRequestID, requestID)
	}
	if !edgeCloud {
		return types.ActionContinue
	}
	if lb.RewritePath != "" {
		// Rewriting :path makes the wrapper clear the route cache, and the
		// rewritten path no longer matches the route the request came in on.
		// The property is read by the Higress Envoy fork; endpoint mode writes
		// no request header, so nothing else depends on the reroute.
		ctx.DisableReroute()
	}
	if lb.EndpointMode {
		// The endpoint is chosen once the body is parsed; the router must not
		// pick one before that, otherwise SetUpstreamOverrideHost is ignored.
		return types.HeaderStopIteration
	}
	lb.applySelection(ctx, lb.pickByLoad(lb.Clusters))
	return types.HeaderStopIteration
}

func (lb *EdgePrefixCacheLoadBalancer) HandleHttpRequestBody(ctx wrapper.HttpContext, body []byte) types.Action {
	if edgeCloud, _ := ctx.GetContext(ctxEdgeCloud).(bool); !edgeCloud {
		return types.ActionContinue
	}
	// The route is already resolved here, so the path can be rewritten without
	// making Envoy look for another route.
	if lb.RewritePath != "" {
		if err := proxywasm.ReplaceHttpRequestHeader(":path", lb.RewritePath); err != nil {
			log.Errorf("[edge_prefix_cache] failed to rewrite path to %s: %v", lb.RewritePath, err)
		}
	}
	blockSize, ok := requestHeaderInt(headerBlockSize)
	if !ok {
		log.Debugf("[edge_prefix_cache] missing %s, keeping load based pick", headerBlockSize)
		return types.ActionContinue
	}
	promptTokens, ok := requestHeaderInt(headerPromptTokens)
	if !ok {
		log.Debugf("[edge_prefix_cache] missing %s, keeping load based pick", headerPromptTokens)
		return types.ActionContinue
	}
	parsed, ok := parseManifest(body, blockSize, promptTokens)
	if !ok {
		log.Debugf("[edge_prefix_cache] request is not a valid edge-cloud manifest, keeping load based pick")
		return types.ActionContinue
	}
	// Cluster mode picks among the configured clusters; endpoint mode only
	// among the addresses Envoy currently lists as healthy for the service.
	candidates := lb.Clusters
	if lb.EndpointMode {
		candidates = lb.requestCandidates()
		if len(candidates) == 0 {
			log.Debugf("[edge_prefix_cache] no eligible endpoint, keeping default load balancing")
			return types.ActionContinue
		}
	}
	if lb.DebugLogCandidates {
		mode := "cluster"
		if lb.EndpointMode {
			mode = "endpoint"
		}
		log.Warnf("[edge_prefix_cache] mode=%s candidates=%v", mode, candidates)
	}

	// The shared index is authoritative when it answers: it holds what every
	// worker and gateway instance observed, while the local index only knows
	// what this worker routed. A chain without full blocks has nothing to look
	// up, and any failure falls back to the local index.
	if lb.redis.usable() && len(parsed.full) > 0 {
		err := lb.redis.read(parsed.model, parsed.blockSize, candidates, parsed.full,
			func(hits map[string]int, readErr error) {
				source := "redis"
				if readErr != nil {
					lb.metrics.redisReadFailed()
					hits = lb.localHits(parsed, candidates)
					source = "local"
				} else {
					lb.metrics.redisReadSucceeded()
				}
				lb.decide(ctx, parsed, candidates, hits, source)
				if resumeErr := proxywasm.ResumeHttpRequest(); resumeErr != nil {
					log.Errorf("[edge_prefix_cache] failed to resume the request after the redis read: %v", resumeErr)
				}
			})
		if err == nil {
			return types.ActionPause
		}
		lb.metrics.redisReadFailed()
		lb.redis.trip("read", err)
	}
	lb.decide(ctx, parsed, candidates, lb.localHits(parsed, candidates), "local")
	return types.ActionContinue
}

// localHits is what this worker alone observed, used whenever the shared
// index is unavailable.
func (lb *EdgePrefixCacheLoadBalancer) localHits(parsed manifest, candidates []string) map[string]int {
	hits := make(map[string]int, len(candidates))
	for _, cluster := range candidates {
		hits[cluster] = lb.index.matched(cluster, parsed.model, parsed.blockSize, parsed.full)
	}
	return hits
}

// decide applies the pick for the given hit counts and records on the context
// what the feedback needs later.
func (lb *EdgePrefixCacheLoadBalancer) decide(ctx wrapper.HttpContext, parsed manifest, candidates []string, hits map[string]int, source string) {
	if lb.DebugLogCandidates {
		fingerprint := fnv.New32a()
		for _, digest := range parsed.full {
			fingerprint.Write(digest)
		}
		log.Warnf("[edge_prefix_cache] chain model=%s block_size=%d blocks=%d fingerprint=%08x hits=%v source=%s",
			parsed.model, parsed.blockSize, len(parsed.full), fingerprint.Sum32(), hits, source)
	}
	selected := lb.selectCluster(parsed, hits, candidates)
	lb.applySelection(ctx, selected)
	lb.metrics.requestSelected(selected, hits[selected])
	ctx.SetContext(ctxModel, parsed.model)
	ctx.SetContext(ctxBlockSize, parsed.blockSize)
	ctx.SetContext(ctxDigests, parsed.full)
	ctx.SetContext(ctxPredicted, hits[selected])
	log.Debugf("[edge_prefix_cache] selected=%s blocks=%d predicted_hit_blocks=%d source=%s",
		selected, len(parsed.full), hits[selected], source)
	if lb.DebugLogCandidates {
		log.Warnf("[edge_prefix_cache] selected=%s blocks=%d predicted_hit_blocks=%d source=%s",
			selected, len(parsed.full), hits[selected], source)
	}
}

// requestCandidates returns the endpoints that may receive the request: the
// configured ones that Envoy currently lists as healthy, or every healthy
// endpoint when none is configured. An address outside the host set would be
// rejected by the router with upstream_host_not_found, unless
// AllowUnknownEndpoints is set.
func (lb *EdgePrefixCacheLoadBalancer) requestCandidates() []string {
	if len(lb.Clusters) > 0 && lb.AllowUnknownEndpoints {
		return append([]string(nil), lb.Clusters...)
	}
	hosts, err := proxywasm.GetUpstreamHosts()
	if err != nil {
		log.Debugf("[edge_prefix_cache] failed to list upstream hosts: %v", err)
		return nil
	}
	healthy := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		if gjson.Get(host[1], "health_status").String() == "Healthy" {
			healthy[host[0]] = struct{}{}
		}
	}
	if len(lb.Clusters) == 0 {
		eligible := make([]string, 0, len(healthy))
		for address := range healthy {
			eligible = append(eligible, address)
		}
		sort.Strings(eligible)
		return eligible
	}
	eligible := make([]string, 0, len(lb.Clusters))
	for _, address := range lb.Clusters {
		if _, ok := healthy[address]; ok {
			eligible = append(eligible, address)
		}
	}
	return eligible
}

// selectCluster prefers the candidate with the longest predicted prefix. A hit
// gap smaller than the configured threshold is not worth overriding the load
// signal, so near ties fall back to the least busy candidate.
func (lb *EdgePrefixCacheLoadBalancer) selectCluster(parsed manifest, hits map[string]int, base []string) string {
	candidates := lb.available(base)
	if lb.DebugLogCandidates && len(candidates) != len(base) {
		log.Warnf("[edge_prefix_cache] candidates filtered base=%v available=%v", base, candidates)
	}
	best := 0
	for _, cluster := range candidates {
		if hits[cluster] > best {
			best = hits[cluster]
		}
	}
	if best == 0 {
		return lb.pickFallback(parsed, candidates)
	}

	if lb.ExploreRatio > 0 && rand.Float64() < lb.ExploreRatio {
		unknown := make([]string, 0, len(candidates))
		for _, cluster := range candidates {
			if hits[cluster] == 0 && !lb.index.observed(cluster, parsed.model, parsed.blockSize) {
				unknown = append(unknown, cluster)
			}
		}
		if len(unknown) > 0 {
			picked := unknown[rand.Intn(len(unknown))]
			if lb.DebugLogCandidates {
				log.Warnf("[edge_prefix_cache] explore picked=%s unknown=%v hits=%v", picked, unknown, hits)
			}
			return picked
		}
	}

	gap := lb.MinHitGapBlocks
	if ratioGap := int(math.Ceil(lb.MinHitGapRatio * float64(len(parsed.full)))); ratioGap > gap {
		gap = ratioGap
	}
	top := make([]string, 0, len(candidates))
	for _, cluster := range candidates {
		if hits[cluster] >= best-gap {
			top = append(top, cluster)
		}
	}
	if len(top) == 1 {
		return top[0]
	}
	return lb.pickFallback(parsed, top)
}

// pickFallback chooses among candidates that the prefix hits cannot tell
// apart. prefix_hash keeps one prefix on one cloud, so the cloud builds up
// its cache instead of every cloud prefilling the same prefix; the load guard
// steps aside when that cloud is clearly busier than the least busy one.
func (lb *EdgePrefixCacheLoadBalancer) pickFallback(parsed manifest, candidates []string) string {
	lb.metrics.usedFallback()
	if lb.Fallback != FallbackPrefixHash || len(candidates) == 0 {
		return lb.pickByLoad(candidates)
	}
	ordered := append([]string(nil), candidates...)
	sort.Strings(ordered)
	hasher := fnv.New32a()
	hasher.Write([]byte(parsed.model))
	hasher.Write([]byte(strconv.Itoa(parsed.blockSize)))
	for _, digest := range parsed.full {
		hasher.Write(digest)
	}
	picked := ordered[int(hasher.Sum32())%len(ordered)]
	if lb.LoadGuardDelta < 0 {
		return picked
	}

	lb.mu.Lock()
	pickedInflight := lb.inflight[picked]
	leastInflight := pickedInflight
	for _, candidate := range candidates {
		if lb.inflight[candidate] < leastInflight {
			leastInflight = lb.inflight[candidate]
		}
	}
	lb.mu.Unlock()
	if pickedInflight-leastInflight > lb.LoadGuardDelta {
		return lb.pickByLoad(candidates)
	}
	return picked
}

func (lb *EdgePrefixCacheLoadBalancer) HandleHttpResponseHeaders(ctx wrapper.HttpContext) types.Action {
	status, _ := proxywasm.GetHttpResponseHeader(headerStatusCode)
	ctx.SetContext(ctxStatus, status)
	if edgeCloud, _ := ctx.GetContext(ctxEdgeCloud).(bool); !edgeCloud {
		return types.ActionContinue
	}
	if !isSuccessStatus(status) {
		if selected, _ := ctx.GetContext(ctxSelected).(string); selected != "" {
			lb.markFailure(selected)
		}
		return types.ActionContinue
	}
	// The cloud puts the hit count in the response headers and repeats it in
	// the startup frame, because a gateway may drop response headers.
	if raw, err := proxywasm.GetHttpResponseHeader(headerHitBlocks); err == nil && raw != "" {
		if hit, ok := parseNonNegativeInt(raw); ok {
			lb.applyFeedback(ctx, hit, "response_header")
		}
	}
	return types.ActionContinue
}

func (lb *EdgePrefixCacheLoadBalancer) HandleHttpStreamingResponseBody(ctx wrapper.HttpContext, data []byte, endOfStream bool) []byte {
	if done, _ := ctx.GetContext(ctxFeedbackDone).(bool); done {
		return data
	}
	if edgeCloud, _ := ctx.GetContext(ctxEdgeCloud).(bool); !edgeCloud {
		return data
	}
	lb.readStartupFrame(ctx, data)
	return data
}

func (lb *EdgePrefixCacheLoadBalancer) HandleHttpResponseBody(ctx wrapper.HttpContext, body []byte) types.Action {
	if done, _ := ctx.GetContext(ctxFeedbackDone).(bool); done {
		return types.ActionContinue
	}
	if edgeCloud, _ := ctx.GetContext(ctxEdgeCloud).(bool); !edgeCloud {
		return types.ActionContinue
	}
	lb.readStartupFrame(ctx, body)
	return types.ActionContinue
}

// readStartupFrame inspects complete SSE events until the startup control
// message is readable, and never buffers more than MaxFirstFrameBytes so a
// long lived stream stays a pass-through.
func (lb *EdgePrefixCacheLoadBalancer) readStartupFrame(ctx wrapper.HttpContext, data []byte) {
	buffer, _ := ctx.GetContext(ctxFrameBuffer).([]byte)
	if len(buffer)+len(data) > lb.MaxFirstFrameBytes {
		ctx.SetContext(ctxFeedbackDone, true)
		return
	}
	buffer = append(buffer, data...)

	events := strings.Split(string(buffer), "\n\n")
	rest := events[len(events)-1]
	content, _ := ctx.GetContext(ctxFrameContent).(string)
	for _, event := range events[:len(events)-1] {
		payload, ok := sseDataPayload(event)
		if !ok {
			continue
		}
		piece := gjson.Get(payload, "choices.0.delta.content").String()
		if piece == "" {
			continue
		}
		content += piece
		message, ok := parseControlMessage(content)
		if !ok {
			continue
		}
		if expected, _ := ctx.GetContext(ctxRequestID).(string); expected != "" && message.requestID != expected {
			log.Warnf("[edge_prefix_cache] startup frame request id mismatch, skipping feedback")
			ctx.SetContext(ctxFeedbackDone, true)
			return
		}
		lb.applyFeedback(ctx, message.hitBlocks, "startup_frame")
		return
	}
	ctx.SetContext(ctxFrameContent, content)
	ctx.SetContext(ctxFrameBuffer, []byte(rest))
}

func (lb *EdgePrefixCacheLoadBalancer) HandleHttpStreamDone(ctx wrapper.HttpContext) {
	selected, _ := ctx.GetContext(ctxSelected).(string)
	if selected != "" {
		lb.mu.Lock()
		lb.inflight[selected]--
		lb.mu.Unlock()
		lb.metrics.requestDone(selected)
	}
	if feedback, ok := ctx.GetContext(ctxRedisWrite).(redisWrite); ok {
		if dispatched, err := lb.redis.write(feedback, time.Now().UnixMilli()); err != nil {
			lb.metrics.redisWriteFailed()
		} else if dispatched {
			lb.metrics.redisWriteSucceeded()
		}
	}
	lb.reportMissingFeedback(ctx, selected)
}

// reportMissingFeedback flags a routed request the cloud answered without any
// hit count: the index cannot be corrected for it, so the prediction silently
// stops tracking what the cloud holds.
func (lb *EdgePrefixCacheLoadBalancer) reportMissingFeedback(ctx wrapper.HttpContext, selected string) {
	if selected == "" {
		return
	}
	if edgeCloud, _ := ctx.GetContext(ctxEdgeCloud).(bool); !edgeCloud {
		return
	}
	if done, _ := ctx.GetContext(ctxFeedbackDone).(bool); done {
		return
	}
	status, _ := ctx.GetContext(ctxStatus).(string)
	if !isSuccessStatus(status) {
		return
	}
	lb.metrics.noFeedback()
	lb.warnThrottled("feedback_missing",
		"[edge_prefix_cache] no hit feedback from target=%s status=%s, the index stays uncorrected for this request",
		selected, status)
}

// applyFeedback records the blocks the cloud confirmed as cached and drops the
// over-predicted tail. The reported hit is a replica hint, so truncation only
// happens on a clear miss; a lagging answer must not wipe a correct entry.
func (lb *EdgePrefixCacheLoadBalancer) applyFeedback(ctx wrapper.HttpContext, hitBlocks int, source string) {
	ctx.SetContext(ctxFeedbackDone, true)
	selected, _ := ctx.GetContext(ctxSelected).(string)
	digests, _ := ctx.GetContext(ctxDigests).([][]byte)
	model, _ := ctx.GetContext(ctxModel).(string)
	blockSize, _ := ctx.GetContext(ctxBlockSize).(int)
	predicted, _ := ctx.GetContext(ctxPredicted).(int)
	requestStart, _ := ctx.GetContext(ctxRequestStart).(int64)
	if selected == "" || len(digests) == 0 {
		return
	}
	if hitBlocks > len(digests) {
		hitBlocks = len(digests)
	}
	if hitBlocks < 0 {
		hitBlocks = 0
	}

	lb.index.confirm(selected, model, blockSize, digests, hitBlocks, time.Now().UnixMilli())
	removed := 0
	if predicted > hitBlocks {
		gap := predicted - hitBlocks
		if gap >= lb.CorrectMinGapBlocks || float64(gap)/float64(predicted) > lb.CorrectMinGapRatio {
			removed = lb.index.truncate(selected, model, blockSize, digests, hitBlocks, predicted, requestStart)
		}
	}
	lb.metrics.feedbackApplied(hitBlocks, removed)
	log.Debugf("[edge_prefix_cache] feedback source=%s cluster=%s predicted=%d actual=%d truncated=%d index_size=%d",
		source, selected, predicted, hitBlocks, removed, lb.index.size(selected))
	if lb.DebugLogCandidates {
		log.Warnf("[edge_prefix_cache] feedback source=%s target=%s predicted=%d actual=%d truncated=%d index_size=%d",
			source, selected, predicted, hitBlocks, removed, lb.index.size(selected))
	}
	// The shared index is written when the stream ends: the response is
	// already flowing, and a call dispatched here must not outlive the request
	// that produced the feedback.
	ctx.SetContext(ctxRedisWrite, redisWrite{
		dp:         selected,
		model:      model,
		blockSize:  blockSize,
		digests:    digests,
		hit:        hitBlocks,
		predicted:  predicted,
		notAfterMs: requestStart,
	})
}

// applySelection releases a previous pick of the same request before applying
// the new one, so the load counters stay consistent when the body refines the
// decision made on the headers.
func (lb *EdgePrefixCacheLoadBalancer) applySelection(ctx wrapper.HttpContext, cluster string) {
	lb.mu.Lock()
	if previous, ok := ctx.GetContext(ctxSelected).(string); ok && previous != "" {
		lb.inflight[previous]--
		lb.total[previous]--
	}
	lb.inflight[cluster]++
	lb.total[cluster]++
	lb.mu.Unlock()

	ctx.SetContext(ctxSelected, cluster)
	if lb.EndpointMode {
		if err := proxywasm.SetUpstreamOverrideHost([]byte(cluster)); err != nil {
			log.Errorf("[edge_prefix_cache] failed to override upstream host %s: %v", cluster, err)
		}
		return
	}
	if err := proxywasm.ReplaceHttpRequestHeader(lb.ClusterHeader, cluster); err != nil {
		log.Errorf("[edge_prefix_cache] failed to set %s: %v", lb.ClusterHeader, err)
	}
}

func (lb *EdgePrefixCacheLoadBalancer) available(base []string) []string {
	now := time.Now().UnixMilli()
	lb.mu.Lock()
	defer lb.mu.Unlock()

	available := make([]string, 0, len(base))
	totalRequests := 0
	for _, cluster := range base {
		totalRequests += lb.total[cluster]
		if lb.cooldownUntil[cluster] > now {
			continue
		}
		available = append(available, cluster)
	}
	if len(available) == 0 {
		available = append(available, base...)
	}
	if totalRequests == 0 || lb.RateLimit >= 1.0 {
		// A limit of 1.0 or more cannot be exceeded, so it means "no limit".
		return available
	}
	withinLimit := make([]string, 0, len(available))
	for _, cluster := range available {
		// The bound is inclusive: a candidate that served every request so far
		// stays eligible, which is what the prefix hash relies on.
		if float64(lb.total[cluster])/float64(totalRequests) <= lb.RateLimit {
			withinLimit = append(withinLimit, cluster)
		}
	}
	if len(withinLimit) > 0 {
		return withinLimit
	}
	return available
}

func (lb *EdgePrefixCacheLoadBalancer) pickByLoad(candidates []string) string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	best := candidates[0]
	for _, cluster := range candidates[1:] {
		if lb.inflight[cluster] < lb.inflight[best] ||
			(lb.inflight[cluster] == lb.inflight[best] && rand.Intn(2) == 0) {
			best = cluster
		}
	}
	return best
}

func (lb *EdgePrefixCacheLoadBalancer) markFailure(cluster string) {
	lb.mu.Lock()
	lb.cooldownUntil[cluster] = time.Now().UnixMilli() + lb.FailureCooldownMs
	lb.mu.Unlock()
	lb.metrics.targetFailed()
	lb.warnThrottled("upstream_failure", "[edge_prefix_cache] target %s failed, cooling down for %dms",
		cluster, lb.FailureCooldownMs)
}

// warnThrottled logs the first occurrence of a kind per interval, so a
// persistent condition stays visible without flooding the log. The counters
// move on every occurrence either way.
func (lb *EdgePrefixCacheLoadBalancer) warnThrottled(kind string, format string, args ...interface{}) {
	now := time.Now().UnixMilli()
	lb.mu.Lock()
	allowed := now-lb.lastWarn[kind] >= lb.WarnIntervalMs
	if allowed {
		lb.lastWarn[kind] = now
	}
	lb.mu.Unlock()
	if allowed {
		log.Warnf(format, args...)
	}
}

func requestHeaderInt(name string) (int, bool) {
	raw, err := proxywasm.GetHttpRequestHeader(name)
	if err != nil || raw == "" {
		return 0, false
	}
	return parseNonNegativeInt(raw)
}

// parseNonNegativeInt mirrors the strictness of the cloud parser: only plain
// ASCII decimal digits are accepted.
func parseNonNegativeInt(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for _, char := range raw {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return value, true
}

func isSuccessStatus(status string) bool {
	code, ok := parseNonNegativeInt(status)
	return ok && code >= 200 && code < 300
}

func sseDataPayload(event string) (string, bool) {
	for _, line := range strings.Split(event, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			return "", false
		}
		return payload, true
	}
	return "", false
}

type controlMessage struct {
	requestID string
	hitBlocks int
}

func parseControlMessage(content string) (controlMessage, bool) {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "{") {
		return controlMessage{}, false
	}
	parsed := gjson.Parse(trimmed)
	if parsed.Get("type").String() != controlMsgType {
		return controlMessage{}, false
	}
	hit := parsed.Get("hit_blocks")
	if !hit.Exists() {
		return controlMessage{}, false
	}
	return controlMessage{
		requestID: parsed.Get("request_id").String(),
		hitBlocks: int(hit.Int()),
	}, true
}
