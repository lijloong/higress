package edge_prefix_cache

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/resp"
)

// discardLog stands in for the plugin logger, which the wrapper only installs
// once the gateway starts the plugin.
type discardLog struct{}

func (discardLog) Trace(string)                     {}
func (discardLog) Tracef(string, ...interface{})    {}
func (discardLog) Debug(string)                     {}
func (discardLog) Debugf(string, ...interface{})    {}
func (discardLog) Info(string)                      {}
func (discardLog) Infof(string, ...interface{})     {}
func (discardLog) Warn(string)                      {}
func (discardLog) Warnf(string, ...interface{})     {}
func (discardLog) Error(string)                     {}
func (discardLog) Errorf(string, ...interface{})    {}
func (discardLog) Critical(string)                  {}
func (discardLog) Criticalf(string, ...interface{}) {}
func (discardLog) ResetID(string)                   {}

func TestMain(m *testing.M) {
	log.SetPluginLog(discardLog{})
	os.Exit(m.Run())
}

// fakeRedis answers synchronously, which is what the gateway does through the
// callback once a dispatched call comes back.
type fakeRedis struct {
	err      error
	response resp.Value
	calls    int
	script   string
	numkeys  int
	keys     []interface{}
	args     []interface{}
}

func (fake *fakeRedis) Eval(script string, numkeys int, keys, args []interface{}, callback wrapper.RedisResponseCallback) error {
	fake.calls++
	fake.script, fake.numkeys, fake.keys, fake.args = script, numkeys, keys, args
	if fake.err != nil {
		return fake.err
	}
	if callback != nil {
		callback(fake.response)
	}
	return nil
}

func newTestRedisIndex(client redisEvaler) *redisIndex {
	return &redisIndex{
		client:         client,
		keyPrefix:      DefaultRedisKeyPrefix,
		keyTTL:         DefaultRedisKeyTTL,
		circuitBreakMs: DefaultRedisCircuitBreakMs,
	}
}

func hitCounts(counts ...int) resp.Value {
	values := make([]resp.Value, 0, len(counts))
	for _, count := range counts {
		values = append(values, resp.IntegerValue(count))
	}
	return resp.ArrayValue(values)
}

func TestRedisNilIndexIsSafe(t *testing.T) {
	var index *redisIndex
	if index.usable() {
		t.Fatalf("a policy without redis must never be usable")
	}
	index.trip("read", errors.New("boom"))
	if dispatched, err := index.write(redisWrite{}, 0); dispatched || err != nil {
		t.Fatalf("a nil index must not dispatch, got %v, %v", dispatched, err)
	}
}

func TestRedisConfigDisabledWithoutService(t *testing.T) {
	index, err := parseRedisConfig(gjson.Parse(`{}`))
	if err != nil || index != nil {
		t.Fatalf("expected no redis index, got %v, %v", index, err)
	}
}

func TestRedisConfigExplicitlyDisabled(t *testing.T) {
	index, err := parseRedisConfig(gjson.Parse(`{"serviceFQDN":"redis.static","servicePort":6379,"redis_enabled":false}`))
	if err != nil || index != nil {
		t.Fatalf("expected the index to stay disabled, got %v, %v", index, err)
	}
}

func TestRedisConfigRejects(t *testing.T) {
	cases := map[string]string{
		"service without port":    `{"serviceFQDN":"redis.static"}`,
		"port without service":    `{"servicePort":6379}`,
		"enabled without service": `{"redis_enabled":true}`,
		"zero ttl":                `{"serviceFQDN":"redis.static","servicePort":6379,"redisKeyTTL":0}`,
		"negative circuit break":  `{"serviceFQDN":"redis.static","servicePort":6379,"redis_circuit_break_ms":-1}`,
		"negative database":       `{"serviceFQDN":"redis.static","servicePort":6379,"database":-1}`,
		"prefix with hash tag":    `{"serviceFQDN":"redis.static","servicePort":6379,"redis_key_prefix":"a{b}"}`,
	}
	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRedisConfig(gjson.Parse(config)); err == nil {
				t.Fatalf("expected an error")
			}
		})
	}
}

func TestRedisConfigDefaults(t *testing.T) {
	index, err := parseRedisConfig(gjson.Parse(`{"serviceFQDN":"redis.static","servicePort":6379}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if index.serviceFQDN != "redis.static" || index.servicePort != 6379 {
		t.Fatalf("unexpected service: %+v", index)
	}
	if index.keyPrefix != DefaultRedisKeyPrefix || index.keyTTL != DefaultRedisKeyTTL {
		t.Fatalf("unexpected key defaults: %+v", index)
	}
	if index.timeoutMs != DefaultRedisTimeoutMs || index.circuitBreakMs != DefaultRedisCircuitBreakMs {
		t.Fatalf("unexpected call defaults: %+v", index)
	}
}

func TestRedisConfigOverrides(t *testing.T) {
	index, err := parseRedisConfig(gjson.Parse(`{"service_fqdn":"redis.static","service_port":6379,` +
		`"redis_key_ttl":60,"redis_key_prefix":"edge:epc","timeout":250,"database":2,` +
		`"username":"u","password":"p","redis_circuit_break_ms":0}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if index.serviceFQDN != "redis.static" || index.servicePort != 6379 {
		t.Fatalf("unexpected service: %+v", index)
	}
	if index.keyTTL != 60 || index.keyPrefix != "edge:epc" || index.timeoutMs != 250 || index.database != 2 {
		t.Fatalf("unexpected overrides: %+v", index)
	}
	if index.username != "u" || index.password != "p" || index.circuitBreakMs != 0 {
		t.Fatalf("unexpected overrides: %+v", index)
	}
}

func TestRedisKeyKeepsOneNamespaceInOneSlot(t *testing.T) {
	index := newTestRedisIndex(&fakeRedis{})
	first := index.key("qwen", 896, "10.0.0.1:9333")
	second := index.key("qwen", 896, "10.0.0.1:9433")
	if first != "higress:edge_prefix_cache:{qwen|896}:10.0.0.1:9333" {
		t.Fatalf("unexpected key %q", first)
	}
	if !strings.HasPrefix(second, "higress:edge_prefix_cache:{qwen|896}:") {
		t.Fatalf("every DP of one namespace must share the hash tag, got %q", second)
	}
	if index.key("qwen", 4, "dp") == index.key("qwen", 8, "dp") {
		t.Fatalf("the block size must isolate namespaces")
	}
	if got := index.key("a{b}c", 4, "dp"); got != "higress:edge_prefix_cache:{a%7Bb%7Dc|4}:dp" {
		t.Fatalf("a model name must not end the hash tag early, got %q", got)
	}
}

func TestRedisReadReportsHitsPerCandidate(t *testing.T) {
	client := &fakeRedis{response: hitCounts(3, 1)}
	index := newTestRedisIndex(client)
	digests := chain(1, 2, 3, 4)

	var hits map[string]int
	var readErr error
	if err := index.read("qwen", 4, []string{"dp-a", "dp-b"}, digests, func(got map[string]int, err error) {
		hits, readErr = got, err
	}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if readErr != nil {
		t.Fatalf("read: %v", readErr)
	}
	if hits["dp-a"] != 3 || hits["dp-b"] != 1 {
		t.Fatalf("unexpected hits %v", hits)
	}
	if client.script != redisReadLua || client.numkeys != 2 || len(client.keys) != 2 || len(client.args) != len(digests) {
		t.Fatalf("unexpected call: script=%q numkeys=%d keys=%v args=%v", client.script, client.numkeys, client.keys, client.args)
	}
	if client.keys[0] != index.key("qwen", 4, "dp-a") || client.keys[1] != index.key("qwen", 4, "dp-b") {
		t.Fatalf("unexpected keys %v", client.keys)
	}
	if client.args[0] != digestField(digests[0]) {
		t.Fatalf("unexpected digest field %v", client.args[0])
	}
	if !index.usable() {
		t.Fatalf("a successful read must leave the breaker closed")
	}
}

func TestRedisReadErrorOpensBreaker(t *testing.T) {
	client := &fakeRedis{response: resp.ErrorValue(errors.New("cannot connect to redis cluster"))}
	index := newTestRedisIndex(client)

	called := false
	if err := index.read("qwen", 4, []string{"dp-a"}, chain(1), func(hits map[string]int, err error) {
		called = true
		if err == nil || hits != nil {
			t.Fatalf("expected an error without hits, got %v, %v", hits, err)
		}
	}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !called {
		t.Fatalf("the callback must run so the paused request can resume")
	}
	if index.usable() {
		t.Fatalf("a failed read must open the breaker")
	}
}

func TestRedisReadDispatchErrorSkipsCallback(t *testing.T) {
	client := &fakeRedis{err: errors.New("redis client is not ready, please call Init() first")}
	index := newTestRedisIndex(client)

	called := false
	err := index.read("qwen", 4, []string{"dp-a"}, chain(1), func(map[string]int, error) { called = true })
	if err == nil {
		t.Fatalf("expected the dispatch error")
	}
	if called {
		t.Fatalf("a call that was never dispatched must not resume the request")
	}
}

func TestRedisBreakerClosesAgain(t *testing.T) {
	index := newTestRedisIndex(&fakeRedis{})
	index.trip("read", errors.New("boom"))
	if index.usable() {
		t.Fatalf("expected the breaker to be open")
	}
	index.disabledUntil = 0
	if !index.usable() {
		t.Fatalf("the breaker must close once the window has passed")
	}

	index.circuitBreakMs = 0
	index.trip("read", errors.New("boom"))
	if !index.usable() {
		t.Fatalf("a zero break window must not disable the index")
	}
}

func TestParseRedisHitsRejectsUnexpectedReplies(t *testing.T) {
	candidates := []string{"dp-a", "dp-b"}
	if _, err := parseRedisHits(hitCounts(1), candidates); err == nil {
		t.Fatalf("expected a reply of the wrong length to be rejected")
	}
	if _, err := parseRedisHits(resp.StringValue("dp-a"), candidates); err == nil {
		t.Fatalf("expected a reply that is not an array to be rejected")
	}
	if _, err := parseRedisHits(resp.ErrorValue(errors.New("ERR")), candidates); err == nil {
		t.Fatalf("expected an error reply to be rejected")
	}
	hits, err := parseRedisHits(hitCounts(0, 2), candidates)
	if err != nil || hits["dp-a"] != 0 || hits["dp-b"] != 2 {
		t.Fatalf("unexpected hits %v, %v", hits, err)
	}
}

func TestRedisWriteArgs(t *testing.T) {
	feedback := redisWrite{dp: "dp-a", model: "qwen", blockSize: 4, digests: chain(1, 2, 3), hit: 2, predicted: 3, notAfterMs: 1000}
	args := feedback.args(1800, 2000)
	if len(args) != 5+len(feedback.digests) {
		t.Fatalf("unexpected argument count %d", len(args))
	}
	if args[0] != int64(2000) || args[1] != 1800 || args[2] != 2 || args[3] != 3 || args[4] != int64(1000) {
		t.Fatalf("unexpected header arguments %v", args[:5])
	}
	if args[5] != digestField(feedback.digests[0]) || args[7] != digestField(feedback.digests[2]) {
		t.Fatalf("unexpected digest arguments %v", args[5:])
	}
}

func TestRedisWriteArgsClampCounts(t *testing.T) {
	feedback := redisWrite{digests: chain(1, 2), hit: 9, predicted: 0, notAfterMs: 1}
	args := feedback.args(60, 5)
	if args[2] != 2 || args[3] != 2 {
		t.Fatalf("counts must be clamped to the chain, got hit=%v predicted=%v", args[2], args[3])
	}
}

func TestRedisWriteDispatchesFeedback(t *testing.T) {
	client := &fakeRedis{response: resp.IntegerValue(1)}
	index := newTestRedisIndex(client)
	dispatched, err := index.write(redisWrite{dp: "dp-a", model: "qwen", blockSize: 4, digests: chain(1, 2), hit: 1, predicted: 2, notAfterMs: 1000}, 2000)
	if err != nil || !dispatched {
		t.Fatalf("expected the feedback to be dispatched, got %v, %v", dispatched, err)
	}

	if client.calls != 1 || client.script != redisWriteLua || client.numkeys != 1 {
		t.Fatalf("unexpected call: %+v", client)
	}
	if client.keys[0] != index.key("qwen", 4, "dp-a") {
		t.Fatalf("unexpected key %v", client.keys[0])
	}
}

func TestRedisWriteFailureIsReported(t *testing.T) {
	client := &fakeRedis{err: errors.New("redis client is not ready")}
	index := newTestRedisIndex(client)
	dispatched, err := index.write(redisWrite{dp: "dp-a", model: "qwen", blockSize: 4, digests: chain(1)}, 2000)
	if dispatched || err == nil {
		t.Fatalf("expected a failed dispatch, got %v, %v", dispatched, err)
	}
	if index.usable() {
		t.Fatalf("a failed write must open the breaker")
	}
}

func TestRedisWriteSkippedWhileBreakerOpen(t *testing.T) {
	client := &fakeRedis{}
	index := newTestRedisIndex(client)
	index.trip("read", errors.New("boom"))
	dispatched, err := index.write(redisWrite{dp: "dp-a", model: "qwen", blockSize: 4, digests: chain(1)}, 2000)
	if dispatched || err != nil {
		t.Fatalf("a write must not be dispatched while the breaker is open, got %v, %v", dispatched, err)
	}
	if client.calls != 0 {
		t.Fatalf("a write must not be dispatched while the breaker is open")
	}
}

func TestRedisHitsDriveSelection(t *testing.T) {
	lb := newTestPolicy(t, twoClusters(`,"explore_ratio":0`))
	lb.redis = newTestRedisIndex(&fakeRedis{response: hitCounts(1, 3)})
	parsed := manifest{model: "qwen", blockSize: 4, full: chain(1, 2, 3)}
	candidates := []string{"dp-a", "dp-b"}

	var hits map[string]int
	if err := lb.redis.read(parsed.model, parsed.blockSize, candidates, parsed.full, func(got map[string]int, err error) {
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		hits = got
	}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got := lb.selectCluster(parsed, hits, candidates); got != "dp-b" {
		t.Fatalf("expected the candidate with the longer shared prefix, got %s", got)
	}
	if lb.localHits(parsed, candidates)["dp-b"] != 0 {
		t.Fatalf("the local index must know nothing in this test")
	}
}
