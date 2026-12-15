package edge_prefix_cache

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/resp"
)

const (
	// The read runs while the request is paused, so the budget is a request
	// latency budget, not the 3000ms the other policies use.
	DefaultRedisTimeoutMs      = 100
	DefaultRedisKeyTTL         = 1800
	DefaultRedisCircuitBreakMs = 5000
	DefaultRedisKeyPrefix      = "higress:edge_prefix_cache"
)

// redisEvaler is the part of wrapper.RedisClient this policy needs, so the
// read and write paths can be driven without a gateway.
type redisEvaler interface {
	Eval(script string, numkeys int, keys, args []interface{}, callback wrapper.RedisResponseCallback) error
}

// redisReadLua reports, per candidate, how many leading digests of the chain
// that candidate is expected to hold. The walk stops at the first miss, like
// the in-memory index: the cloud only credits a contiguous prefix.
const redisReadLua = `local result = {}
for i = 1, #KEYS do
  local matched = 0
  for j = 1, #ARGV do
    if redis.call('HEXISTS', KEYS[i], ARGV[j]) == 1 then
      matched = matched + 1
    else
      break
    end
  end
  result[i] = matched
end
return result`

// redisWriteLua confirms the first hit blocks and drops the over-predicted
// tail. An entry is only dropped when it was confirmed no later than the
// request that reported the shorter hit, so a concurrent confirmation of the
// same block survives.
const redisWriteLua = `local now = tonumber(ARGV[1])
local ttl = tonumber(ARGV[2])
local hit = tonumber(ARGV[3])
local predicted = tonumber(ARGV[4])
local not_after = tonumber(ARGV[5])
for j = 1, hit do
  redis.call('HSET', KEYS[1], ARGV[5 + j], now)
end
if predicted > hit then
  for j = hit + 1, predicted do
    local confirmed = redis.call('HGET', KEYS[1], ARGV[5 + j])
    if confirmed and tonumber(confirmed) <= not_after then
      redis.call('HDEL', KEYS[1], ARGV[5 + j])
    end
  end
end
redis.call('EXPIRE', KEYS[1], ttl)
return 1`

// braceEscaper keeps a model name from ending the hash tag early, which would
// spread the keys of one namespace over several Redis Cluster slots.
var braceEscaper = strings.NewReplacer("{", "%7B", "}", "%7D")

// redisIndex is the shared view of the prefix index: one hash per
// (model, block size, DP) whose fields are the digests that DP confirmed as
// cached, valued with the confirmation time. It keeps the routing hint
// identical across workers and gateway instances; the in-memory index stays in
// charge whenever Redis does not answer.
type redisIndex struct {
	client         redisEvaler
	serviceFQDN    string
	servicePort    int
	username       string
	password       string
	timeoutMs      int
	database       int
	keyPrefix      string
	keyTTL         int
	circuitBreakMs int64

	mu            sync.Mutex
	disabledUntil int64
}

// redisWrite is the feedback of one request, kept on the context until the
// stream ends so the write never outlives the request that produced it.
type redisWrite struct {
	dp         string
	model      string
	blockSize  int
	digests    [][]byte
	hit        int
	predicted  int
	notAfterMs int64
}

// newRedisIndex returns nil when no Redis service is configured, which keeps
// the policy on the in-memory index.
func newRedisIndex(json gjson.Result) (*redisIndex, error) {
	index, err := parseRedisConfig(json)
	if err != nil || index == nil {
		return index, err
	}
	index.connect()
	return index, nil
}

// parseRedisConfig validates the settings without touching the gateway, so the
// configuration can be checked without a running host.
func parseRedisConfig(json gjson.Result) (*redisIndex, error) {
	fqdn := firstString(json, "serviceFQDN", "service_fqdn")
	port, portSet := firstInt(json, "servicePort", "service_port")
	if (fqdn == "") != (!portSet || port <= 0) {
		return nil, errors.New("serviceFQDN and servicePort must be set together")
	}
	configured := fqdn != ""
	if value := json.Get("redis_enabled"); value.Exists() {
		if !value.Bool() {
			return nil, nil
		}
		if !configured {
			return nil, errors.New("redis_enabled requires serviceFQDN and servicePort")
		}
	}
	if !configured {
		return nil, nil
	}

	index := &redisIndex{
		serviceFQDN:    fqdn,
		servicePort:    port,
		username:       json.Get("username").String(),
		password:       json.Get("password").String(),
		timeoutMs:      DefaultRedisTimeoutMs,
		keyPrefix:      DefaultRedisKeyPrefix,
		keyTTL:         DefaultRedisKeyTTL,
		circuitBreakMs: DefaultRedisCircuitBreakMs,
	}
	if value := json.Get("redis_key_prefix").String(); value != "" {
		if strings.ContainsAny(value, "{}") {
			return nil, errors.New("redis_key_prefix must not contain { or }")
		}
		index.keyPrefix = value
	}
	if value, ok := firstInt(json, "redisKeyTTL", "redis_key_ttl"); ok {
		if value <= 0 {
			return nil, errors.New("redisKeyTTL must be positive")
		}
		index.keyTTL = value
	}
	if value, ok := firstInt(json, "redis_circuit_break_ms"); ok {
		if value < 0 {
			return nil, errors.New("redis_circuit_break_ms must not be negative")
		}
		index.circuitBreakMs = int64(value)
	}
	if value, ok := firstInt(json, "timeout"); ok && value > 0 {
		index.timeoutMs = value
	}
	if value, ok := firstInt(json, "database"); ok {
		if value < 0 {
			return nil, errors.New("database must not be negative")
		}
		index.database = value
	}
	return index, nil
}

// connect builds the client. A failed init is not fatal: the client retries on
// the next call, and the local index keeps serving until it succeeds.
//
// Buffering is disabled on purpose: the read runs while the request is paused,
// so the default command buffer of the SDK (3ms or 1024 bytes) would land
// directly on the request latency. The parameters themselves are still sent,
// so a gateway that does not know them behaves the same either way.
func (index *redisIndex) connect() {
	client := wrapper.NewRedisClusterClient(wrapper.FQDNCluster{FQDN: index.serviceFQDN, Port: int64(index.servicePort)})
	if err := client.Init(index.username, index.password, int64(index.timeoutMs),
		wrapper.WithDataBase(index.database), wrapper.WithDisableBuffer()); err != nil {
		log.Warnf("[edge_prefix_cache] redis init failed, the local index stays in charge: %v", err)
	}
	index.client = client
	log.Infof("[edge_prefix_cache] redis index enabled, serviceFQDN: %s, servicePort: %d, timeout: %dms, keyTTL: %ds",
		index.serviceFQDN, index.servicePort, index.timeoutMs, index.keyTTL)
}

// usable reports whether a call may be dispatched. A recent failure opens the
// breaker for a while, so a broken Redis costs a few requests instead of all
// of them.
func (index *redisIndex) usable() bool {
	if index == nil {
		return false
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	return time.Now().UnixMilli() >= index.disabledUntil
}

func (index *redisIndex) trip(op string, err error) {
	if index == nil {
		return
	}
	index.mu.Lock()
	index.disabledUntil = time.Now().UnixMilli() + index.circuitBreakMs
	index.mu.Unlock()
	log.Warnf("[edge_prefix_cache] redis %s failed, using the local index for the next %dms: %v",
		op, index.circuitBreakMs, err)
}

// key keeps every DP of one namespace in the same Redis Cluster slot through
// the hash tag, so all candidates can be asked for in a single script.
func (index *redisIndex) key(model string, blockSize int, dp string) string {
	return index.keyPrefix + ":{" + braceEscaper.Replace(model) + "|" + strconv.Itoa(blockSize) + "}:" + dp
}

// read dispatches one script that reports the expected hit count of every
// candidate. The callback runs exactly once when the call was dispatched; a
// dispatch error is returned instead and no callback follows.
func (index *redisIndex) read(model string, blockSize int, candidates []string, digests [][]byte,
	callback func(map[string]int, error)) error {
	keys := make([]interface{}, 0, len(candidates))
	for _, candidate := range candidates {
		keys = append(keys, index.key(model, blockSize, candidate))
	}
	args := make([]interface{}, 0, len(digests))
	for _, digest := range digests {
		args = append(args, digestField(digest))
	}
	return index.client.Eval(redisReadLua, len(keys), keys, args, func(response resp.Value) {
		hits, err := parseRedisHits(response, candidates)
		if err != nil {
			index.trip("read", err)
			callback(nil, err)
			return
		}
		callback(hits, nil)
	})
}

// write records the feedback of one request. It is fire and forget: the
// response is already on its way, so a failure only costs index freshness. The
// first result reports whether a call was dispatched at all.
func (index *redisIndex) write(feedback redisWrite, nowMs int64) (bool, error) {
	if !index.usable() {
		return false, nil
	}
	keys := []interface{}{index.key(feedback.model, feedback.blockSize, feedback.dp)}
	if err := index.client.Eval(redisWriteLua, len(keys), keys, feedback.args(index.keyTTL, nowMs), nil); err != nil {
		index.trip("write", err)
		return false, err
	}
	return true, nil
}

// args lays the feedback out for redisWriteLua. The counts are clamped to the
// chain length so a bogus report cannot walk past the digests that were sent.
func (feedback redisWrite) args(keyTTL int, nowMs int64) []interface{} {
	hit := feedback.hit
	if hit > len(feedback.digests) {
		hit = len(feedback.digests)
	}
	if hit < 0 {
		hit = 0
	}
	predicted := feedback.predicted
	if predicted > len(feedback.digests) {
		predicted = len(feedback.digests)
	}
	if predicted < hit {
		predicted = hit
	}
	args := make([]interface{}, 0, 5+len(feedback.digests))
	args = append(args, nowMs, keyTTL, hit, predicted, feedback.notAfterMs)
	for _, digest := range feedback.digests {
		args = append(args, digestField(digest))
	}
	return args
}

// digestField is the digest as it appears in the request, so a field can be
// read back from a log or a request body without decoding it first.
func digestField(digest []byte) string {
	return base64.RawURLEncoding.EncodeToString(digest)
}

func parseRedisHits(response resp.Value, candidates []string) (map[string]int, error) {
	if err := response.Error(); err != nil {
		return nil, err
	}
	values := response.Array()
	if len(values) != len(candidates) {
		return nil, fmt.Errorf("expected %d hit counts, got %d", len(candidates), len(values))
	}
	hits := make(map[string]int, len(candidates))
	for position, candidate := range candidates {
		if err := values[position].Error(); err != nil {
			return nil, err
		}
		hits[candidate] = values[position].Integer()
	}
	return hits, nil
}

func firstString(json gjson.Result, names ...string) string {
	for _, name := range names {
		if value := json.Get(name).String(); value != "" {
			return value
		}
	}
	return ""
}

func firstInt(json gjson.Result, names ...string) (int, bool) {
	for _, name := range names {
		if value := json.Get(name); value.Exists() {
			return int(value.Int()), true
		}
	}
	return 0, false
}
