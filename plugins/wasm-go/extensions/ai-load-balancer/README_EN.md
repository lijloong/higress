---
title: AI Load Balance
keywords: [higress, llm, load balance]
description: LLM-oriented load balance policies
---

# Introduction

**Attention**: 
- Version of Higress should >= v2.1.5

This plug-in provides the llm-oriented load balancing capability in a hot-swappable manner. If the plugin is closed, the load balancing strategy will degenerate into the load balancing strategy of the service itself (round robin, local minimum request number, random, consistent hash, etc.).

The configuration is:

| Name                | Type         | Required          | default       | description                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `lb_type`        | string          | optional              | endpoint    | load balance policy type, `endpoint` or `cluster` |
| `lb_policy`      | string          | required              |             | load balance policy type    |
| `lb_config`      | object          | required              |             | configuration for the current load balance type    |

When `lb_type = endpoint`, current supported load balance policies are:

- `global_least_request`: global least request based on redis
- `prefix_cache`: Select the backend node based on the prompt prefix match. If the node cannot be matched by prefix matching, the service node is selected based on the global minimum number of requests.
- `endpoint_metrics`: Load balancing based on metrics exposed by the llm service

When `lb_type = cluster`, current supported load balance policies are:
- `cluster_metrics`: Load balancing based on metrics of clusters
- `cluster_hash`: Consistent hash routing based on a request header value, always routing the same hash key to the same cluster, with weighted traffic distribution
- `edge_prefix_cache`: For the edge-gateway-cloud protocol, predict each cloud DP's prefix cache hit from the block digest chain in the request, route to the best predicted DP, and correct the index with the real hit count the cloud reports back


# Global Least Request
## Introduction

```mermaid
sequenceDiagram
	participant C as Client
	participant H as Higress
	participant R as Redis
	participant H1 as Host1
	participant H2 as Host2

	C ->> H: Send request
	H ->> R: Get host ongoing request number
	R ->> H: Return result
	H ->> R: According to the result, select the host with the smallest number of current requests, host rq count +1.
	R ->> H: Return result
	H ->> H1: Bypass the service's original load balancing strategy and forward the request to the corresponding host
	H1 ->> H: Return result
	H ->> R: host rq count -1
	H ->> C: Receive response
```

## Configuration

| Name                | Type         | required          | default       | description                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `serviceFQDN`      | string          | required              |             | redis FQDN, e.g.  `redis.dns`    |
| `servicePort`      | int             | required              |             | redis port                      |
| `username`         | string          | required              |             | redis username                         |
| `password`         | string          | optional              | ``          | redis password                           |
| `timeout`          | int             | optional              | 3000ms      | redis request timeout                    |
| `database`         | int             | optional              | 0           | redis database number                      |

## Configuration Example

```yaml
lb_type: endpoint
lb_policy: global_least_request
lb_config:
  serviceFQDN: redis.static
  servicePort: 6379
  username: default
  password: '123456'
```

# Prefix Cache
## Introduction
Select pods based on the prompt prefix match to reuse KV Cache. If no node can be matched by prefix match, select the service node based on the global minimum number of requests.

For example, the following request is routed to pod 1:

```json
{
  "model": "qwen-turbo",
  "messages": [
    {
      "role": "user",
      "content": "hi"
    }
  ]
}
```

Then subsequent requests with the same prefix will also be routed to pod 1:

```json
{
  "model": "qwen-turbo",
  "messages": [
    {
      "role": "user",
      "content": "hi"
    },
    {
      "role": "assistant",
      "content": "Hi! How can I assist you today? 😊"
    },
    {
      "role": "user",
      "content": "write a short story aboud 100 words"
    }
  ]
}
```

## Configuration

| Name               | Type            | required              | default     | description                     |
|--------------------|-----------------|-----------------------|-------------|---------------------------------|
| `serviceFQDN`      | string          | required              |             | redis FQDN, e.g.  `redis.dns`   |
| `servicePort`      | int             | required              |             | redis port                      |
| `username`         | string          | required              |             | redis username                  |
| `password`         | string          | optional              | ``          | redis password                  |
| `timeout`          | int             | optional              | 3000ms      | redis request timeout           |
| `database`         | int             | optional              | 0           | redis database number           |
| `redisKeyTTL`      | int             | optional              | 1800s      | prompt prefix key's ttl         |

## Configuration Example

```yaml
lb_type: endpoint
lb_policy: prefix_cache
lb_config:
  serviceFQDN: redis.static
  servicePort: 6379
  username: default
  password: '123456'
```

# Least Busy
## Introduction

wasm implementation for [gateway-api-inference-extension](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/README.md)

```mermaid
sequenceDiagram
	participant C as Client
	participant H as Higress
	participant H1 as Host1
	participant H2 as Host2

	loop fetch metrics periodically
		H ->> H1: /metrics
		H1 ->> H: vllm metrics
		H ->> H2: /metrics
		H2 ->> H: vllm metrics
	end

	C ->> H: request
	H ->> H1: select pod according to vllm metrics, bypassing original service load balance policy
	H1 ->> H: response
	H ->> C: response
```

<!-- flowchart for pod selection:

![](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/docs/scheduler-flowchart.png) -->

## Configuration

| Name                | Type         | Required          | default       | description                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `metric_policy`      | string | required | | How to use the metrics exposed by LLM for load balancing, currently supporting `[default, least, most]` |
| `target_metric`      | string | optional | | The metric name to use. This is valid only when `metric_policy` is `least` or `most` |
| `rate_limit`      | string | optional | 1 | The maximum percentage of requests a single node can receive, 0~1 |

## Configuration Example

Use the algorithm of [gateway-api-inference-extension](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/README.md):

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: default
  rate_limit: 0.6
```

Load balancing based on the current number of queued requests: 

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: least
  target_metric: vllm:num_requests_waiting
  rate_limit: 0.6
```

Load balancing based on the number of requests currently being processed by the GPU:

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: least
  target_metric: vllm:num_requests_running
  rate_limit: 0.6
```

# Cross-service load balancing

## Configuration

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `mode`      | string | required | | how to use cluster metrics, value of `[LeastBusy, LeastTotalLatency, LeastFirstTokenLatency, AdaptiveScore]` |
| `service_list`      | []string | required | | service list of current route |
| `rate_limit`      | string | optional | 1 | The maximum percentage of requests a single node can receive, value of 0~1 |
| `cluster_header` | string | optional | `x-higress-target-cluster` | By retrieving the value of this header, we can determine which backend service to route to |
| `queue_size`      | int | optional | 100 | The metrics is calculated based on the number of most recent requests. |
| `ewma_beta` | float | optional | 0.5 | Historical EWMA weight used by `AdaptiveScore`, value of 0~1 |
| `p2c_choices` | int | optional | 2 | Number of sampled services compared by `AdaptiveScore`; compares all services when the value is not less than the service count |
| `ttft_weight` | float | optional | 0.7 | First-token latency weight used by `AdaptiveScore` |
| `total_latency_weight` | float | optional | 0.3 | Total response latency weight used by `AdaptiveScore` |
| `error_penalty` | float | optional | 3.0 | Cumulative error-rate penalty since the plugin instance started, used by `AdaptiveScore` |
| `failure_cooldown_ms` | int | optional | 30000 | Cooldown duration after a failed request in `AdaptiveScore`; omitted or 0 uses the default |
| `metrics_missing_policy` | string | optional | `least_busy` | Fallback policy when `AdaptiveScore` has no latency samples, defaulting to current in-flight requests |
| `global_inflight_enabled` | bool | optional | false | Whether `AdaptiveScore` uses Redis to track global in-flight requests across gateway instances |
| `serviceFQDN` | string | required when `global_inflight_enabled=true` | | Redis service FQDN |
| `servicePort` | int | required when `global_inflight_enabled=true` | | Redis service port |
| `username` | string | optional | | Redis username |
| `password` | string | optional | empty | Redis password |
| `database` | int | optional | 0 | Redis database number |
| `global_inflight_key_prefix` | string | optional | `higress:adaptive_score_inflight` | Redis key prefix for global in-flight counters. The actual key also includes route and mode |
| `global_inflight_timeout` | int | optional | 3000 | Redis request timeout in milliseconds; omitted or 0 uses the default |
| `global_inflight_key_ttl` | int | optional | 1800 | TTL for global in-flight Redis keys in seconds; omitted or 0 uses the default |

The meanings of the values ​​for `mode` are as follows:

- `LeastBusy`: Routes to the service with the fewest concurrent requests.
- `LeastTotalLatency`: Routes to the service with the lowest response time (RT).
- `LeastFirstTokenLatency`: Routes to the service with the lowest RT for the first packet.
- `AdaptiveScore`: Combines EWMA first-token latency, EWMA total latency, current in-flight requests, and cumulative error rate into a score, then routes to the lowest-score service. It is designed for LLM backends whose latency and load fluctuate continuously.

`AdaptiveScore` computes its error rate from cumulative success and failure counts over the lifetime of the current plugin instance; it does not currently use a time window or decay.

When `global_inflight_enabled` is enabled, `AdaptiveScore` uses Redis Lua to atomically select the service with the lowest score after applying global in-flight pressure, then increments the selected service counter by 1. The counter is decremented when the request stream completes. If Redis initialization, dispatch, or response handling fails, the plugin falls back to local `AdaptiveScore` without blocking the request.

## Configuration Example

```yaml
lb_type: cluster
lb_policy: cluster_metrics
lb_config:
  mode: AdaptiveScore
  rate_limit: 0.6
  ewma_beta: 0.5
  p2c_choices: 2
  ttft_weight: 0.7
  total_latency_weight: 0.3
  error_penalty: 3.0
  failure_cooldown_ms: 30000
  global_inflight_enabled: true
  serviceFQDN: redis.static
  servicePort: 6379
  username: default
  password: ""
  database: 0
  global_inflight_key_prefix: higress:adaptive_score_inflight
  global_inflight_timeout: 3000
  global_inflight_key_ttl: 1800
  service_list:
  - outbound|80||test-1.dns
  - outbound|80||test-2.static
```

# Cluster Hash

## Introduction

Reads a specified request header value and uses FNV-1a consistent hashing to route requests to a fixed upstream cluster. The same hash key always maps to the same cluster, while weighted distribution controls traffic allocation across clusters.

Requires EnvoyFilter `cluster_header` mechanism to be enabled.

## Configuration

| Name | Type | Required | Default | Description |
|------|------|----------|---------|-------------|
| `clusters` | []ClusterEntry | required | - | Cluster list. Sum of all `weight` values must be 100 |
| `hash_header` | string | optional | `x-mse-consumer` | Request header name to read the hash key from |
| `cluster_header` | string | optional | `x-higress-target-cluster` | Request header name to write the selected cluster into |

### ClusterEntry Fields

| Name | Type | Required | Description |
|------|------|----------|-------------|
| `cluster` | string | yes | Upstream cluster name, e.g. `outbound\|443\|\|llm-xxx.internal.static` |
| `weight` | int | yes | Percentage weight. Sum of all cluster weights must be 100 |

## Configuration Example

```yaml
lb_type: cluster
lb_policy: cluster_hash
lb_config:
  clusters:
    - cluster: "outbound|80||llm-test1.internal.static"
      weight: 69
    - cluster: "outbound|443||llm-test2.internal.dns"
      weight: 30
    - cluster: "outbound|443||llm-test3.internal.dns"
      weight: 1
  hash_header: x-mse-consumer
  cluster_header: x-higress-target-cluster
```

If the request is missing the hash header, the plugin returns **403** directly.

# Edge-Cloud Prefix Cache Routing (edge_prefix_cache)

## Introduction

For the edge-gateway-cloud protocol (`edge-cloud-prefix-v1`): the edge sends its input as block digests in `messages` (`ecb1:` full blocks, `ect1:` tail block) and declares `block_size` and `prompt_tokens` in the request body's `lwd_edge_cloud` object. The gateway predicts each cloud DP's prefix cache hit from that digest chain and routes the request to the DP with the longest predicted hit. The cloud reports the real hit count in the `X-Edge-Cloud-Prefix-Hit-Blocks` response header and in the `edge_cloud_probe` startup frame, and the gateway corrects its index with it.

The index only holds digests the gateway observed and the cloud confirmed, so the prediction is an upper bound that can be too high or too low. A wrong pick costs prefill time, never correctness.

Notes:

- the digests are already chained by the edge hasher, so the gateway uses them as opaque keys and never re-chains them;
- index keys are `(model, block_size, digest)`: the digests carry no model, and DPs may hash at different granularities;
- the tail block takes no part in matching or recording, because the cloud hit search only uses full blocks;
- a hit gap below the threshold falls back to least inflight, so a one block difference never overrides an overloaded DP;
- candidates with no index entry are picked with probability `explore_ratio` to fill feedback for cold DPs;
- non edge-cloud requests, malformed digests, a missing or invalid `lwd_edge_cloud` object, or a block count that disagrees with `lwd_edge_cloud.block_size` / `lwd_edge_cloud.prompt_tokens` leave the routing decision to the default load balancer.

With `serviceFQDN` / `servicePort` configured the index is shared through Redis, so every worker and every gateway instance sees the same prediction:

- one hash per `(model, block_size, DP)`, fields are digests and values are the confirmation time in milliseconds, with keys shaped like `higress:edge_prefix_cache:{model|block_size}:dp`; the hash tag keeps all DPs of one namespace in the same slot, so a single Lua call reports the predicted hits of every candidate;
- the read runs in the body phase, with the request paused for one Redis round trip; a failed call or an open breaker falls back to the in-process index, which is the behaviour without Redis;
- the feedback is written back when the stream ends (confirm the first `hit` blocks, truncate the over-predicted tail, refresh the TTL), off the response path.

Two modes: `lb_type: cluster` requires the EnvoyFilter `cluster_header` mechanism, like `cluster_hash`, and fits deployments where every cloud DP is its own service (cluster); `lb_type: endpoint` expects the cloud DPs to be several addresses of the one service the route points to and selects the address through `SetUpstreamOverrideHost`, which needs only the plugin configuration and one route and no EnvoyFilter. The path is left untouched in that mode, so the route path should be `/v1/chat/completions` itself.

## Configuration

| Name | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `clusters` | []ClusterEntry | yes for `lb_type: cluster` | - | Candidate upstreams, one cluster per cloud DP |
| `endpoints` | []string | optional | - | Candidate addresses (`ip:port`) for `lb_type: endpoint`; when empty every healthy address of the routed service is used |
| `cluster_header` | string | optional | `x-higress-target-cluster` | Request header that carries the target cluster |
| `accepted_protocols` | []string | optional | `["edge-cloud-prefix-v1"]` | Protocol versions that take part in routing; add `edge-cloud-prefix-v2` for multimodal |
| `min_hit_gap_blocks` | int | optional | 1 | Below this hit gap the load signal decides |
| `min_hit_gap_ratio` | float | optional | 0.05 | Below this hit gap ratio the load signal decides |
| `explore_ratio` | float | optional | 0 | Probability of picking a candidate with no index entry |
| `rate_limit` | float | optional | 1.0 | Inclusive upper bound of the request share of one cluster; `>= 1.0` means no limit. A value below 1 excludes a candidate that already carries that share, trading prefix stability for balance |
| `failure_cooldown_ms` | int | optional | 30000 | Cooldown after a failed request |
| `correct_min_gap_blocks` | int | optional | 2 | Truncate the index only when the prediction exceeds the real hit by this many blocks |
| `correct_min_gap_ratio` | float | optional | 0.1 | Truncate the index only when the prediction exceeds the real hit by this ratio |
| `max_first_frame_bytes` | int | optional | 65536 | Bounded buffer used to read the startup frame |
| `rewrite_path` | string | optional | - | Path edge-cloud requests are rewritten to; must start with `/`. The cloud listener only serves `POST /v1/chat/completions`. The rewrite runs in the body phase, so the route path can be chosen freely |
| `allow_unknown_endpoints` | bool | optional | false | In `lb_type: endpoint`, allow addresses that are not part of the routed service (useful when the clouds are separate services). Envoy answers 503 `upstream_host_not_found` when the cluster does not contain the address |
| `fallback` | string | optional | `prefix_hash` | Choice when the hits cannot tell candidates apart: `least_inflight` (least inflight, random on ties) or `prefix_hash` (pin one prefix to one cloud so the clouds do not each prefill it) |
| `load_guard_delta` | int | optional | -1 | With the `prefix_hash` fallback, step aside when the picked candidate carries more than this many requests in flight than the least busy one; a negative value disables the guard |
| `debug_log_candidates` | bool | optional | false | Log the candidates, the pick and the hit feedback at warning level, so they show up with the default log level |
| `serviceFQDN` | string | optional | - | Redis service FQDN (for example `redis.static`); together with `servicePort` it enables the shared index |
| `servicePort` | int | optional | - | The **service port** of the Redis service in the gateway: it decides the cluster name `outbound|<port>||<FQDN>` and must match the port of that service in the service source (a fixed-address service created in the console is always 80). The real Redis port is part of the address in the service source |
| `username` | string | optional | empty | Redis username |
| `password` | string | optional | empty | Redis password |
| `database` | int | optional | 0 | Redis database number |
| `timeout` | int | optional | 100 | Redis call timeout in milliseconds; the read runs while the request is paused, so this is a request latency budget |
| `redisKeyTTL` | int | optional | 1800 | TTL of the index keys in seconds, refreshed on every write |
| `redis_key_prefix` | string | optional | `higress:edge_prefix_cache` | Index key prefix; must not contain `{` or `}` |
| `redis_circuit_break_ms` | int | optional | 5000 | How long the shared index stays out of use after a failed Redis call |
| `redis_enabled` | bool | optional | true when a service is configured | Turn the shared index off explicitly and fall back to the in-process index |
| `metrics_enabled` | bool | optional | true | Report the Envoy custom metrics listed under "Metrics and Alerts"; turning it off only affects observability, never the pick |
| `warn_interval_ms` | int | optional | 10000 | Minimum distance between two warnings of the same kind; `0` logs every occurrence. Counters are never throttled |

### ClusterEntry

| Name | Type | Required | Description |
| --- | --- | --- | --- |
| `cluster` | string | yes | Upstream cluster name |
| `capacity_blocks` | int | optional | Index capacity for that DP, in block entries; defaults to 31250 |

## Configuration Example

```yaml
lb_type: cluster
lb_policy: edge_prefix_cache
lb_config:
  clusters:
    - cluster: "outbound|8100||cloud-0-dp-0.internal.static"
      capacity_blocks: 31250
    - cluster: "outbound|8100||cloud-0-dp-1.internal.static"
      capacity_blocks: 31250
    - cluster: "outbound|8100||cloud-1-dp-0.internal.static"
      capacity_blocks: 31250
  explore_ratio: 0.02
  min_hit_gap_ratio: 0.05
  rate_limit: 0.8
```

Candidate clusters must map one to one onto the `(cloud_id, dp_idx)` pairs of the edge topology, otherwise the edge rejects the request when it validates the identity in the startup frame.

Endpoint mode (the two clouds are two addresses of one service):

```yaml
lb_type: endpoint
lb_policy: edge_prefix_cache
lb_config:
  endpoints:
    - "76.76.26.18:9333"
    - "76.76.26.18:9433"
  explore_ratio: 0.02
  min_hit_gap_ratio: 0.05
  rate_limit: 0.8
```

With `endpoints` configured the pick stays within the addresses that are healthy right now; when none of them is, the service default load balancing applies.

Shared index (both clouds read one gateway-side index):

```yaml
lb_type: endpoint
lb_policy: edge_prefix_cache
lb_config:
  endpoints:
    - "76.76.26.18:9333"
    - "76.76.26.18:9433"
  serviceFQDN: redis.static
  servicePort: 80          # must match the port of that service in the service source (80 for a console fixed-address service)
  timeout: 100
  redisKeyTTL: 1800
```

The Redis service must exist as a cluster of the same name: a fixed-address service `redis` (service port 80, address `<redis-ip>:6379`) becomes `outbound|80||redis.static`, so configure `serviceFQDN: redis.static` and `servicePort: 80`; the real Redis port comes from the address in the service source and has nothing to do with `servicePort`. Without `serviceFQDN` / `servicePort` the index lives in the plugin process only, one copy per worker.

## Metrics and Alerts

The policy reports Envoy custom metrics through the proxy-wasm metric host calls. In `localhost:15000/stats` the names carry a `wasmcustom.` prefix (for example `wasmcustom.edge_prefix_cache.requests_total`), while `localhost:15000/stats/prometheus` exports them as `edge_prefix_cache_requests_total` (`.` becomes `_`), which is what the alert expressions use. `<target>` is the candidate address or cluster name, with unsupported characters replaced by `_` and long names truncated with a hash suffix.

| Metric | Type | Meaning |
| --- | --- | --- |
| `edge_prefix_cache.requests_total` | counter | Edge-cloud requests that took part in routing |
| `edge_prefix_cache.selected.<target>_total` | counter | Times that candidate was picked |
| `edge_prefix_cache.inflight.<target>` | gauge | Requests in flight on that candidate, as the plugin sees them |
| `edge_prefix_cache.predicted_hit_blocks_total` | counter | Sum of the predicted hit blocks at pick time |
| `edge_prefix_cache.actual_hit_blocks_total` | counter | Sum of the hit blocks the cloud reported back |
| `edge_prefix_cache.actual_hit_blocks` | histogram | Distribution of the real hit blocks per request |
| `edge_prefix_cache.feedback_total` | counter | Requests that came back with a hit count |
| `edge_prefix_cache.feedback_missing_total` | counter | 2xx responses without any hit count |
| `edge_prefix_cache.fallback_total` | counter | Picks that fell back because the hits could not tell candidates apart |
| `edge_prefix_cache.index_truncated_blocks_total` | counter | Blocks dropped from the index because the prediction was too high |
| `edge_prefix_cache.upstream_failure_total` | counter | Non-2xx upstream responses that triggered a cooldown |
| `edge_prefix_cache.redis_read_total` | counter | Successful shared index reads |
| `edge_prefix_cache.redis_fallback_total` | counter | Shared index reads that failed and fell back to the local index |
| `edge_prefix_cache.redis_write_total` | counter | Successful shared index writes |
| `edge_prefix_cache.redis_error_total` | counter | Failed shared index reads or writes, which open the breaker |

When a metric is unavailable (the gateway does not implement the host call, or rejects a name) the policy logs one warning and stops recording that metric; the pick is unaffected.

Alert logs, throttled per kind by `warn_interval_ms`:

- `no hit feedback from target=... status=...`: the cloud reported no hit, so the index cannot be corrected;
- `target ... failed, cooling down for ...ms`: an upstream failure moved the candidate into cooldown;
- `redis read/write failed, using the local index for the next ...ms`: the shared index breaker opened.

Alert expressions to start from (use the names as exported by `/stats/prometheus`, where Envoy turns `.` into `_`):

```promql
# share of requests without hit feedback
rate(edge_prefix_cache_feedback_missing_total[5m]) / rate(edge_prefix_cache_requests_total[5m]) > 0.1
# prediction persistently above reality (index drift)
rate(edge_prefix_cache_predicted_hit_blocks_total[5m]) / rate(edge_prefix_cache_actual_hit_blocks_total[5m]) > 1.5
# shared index unavailable
rate(edge_prefix_cache_redis_error_total[5m]) > 0
# upstream failures
rate(edge_prefix_cache_upstream_failure_total[5m]) > 0
```
