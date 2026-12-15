---
title: AI负载均衡
keywords: [higress, llm, load balance]
description: 针对LLM服务的负载均衡策略
---

# 功能说明

**注意**：
- Higress网关版本需要>=v2.1.5

对LLM服务提供热插拔的负载均衡策略，如果关闭插件，负载均衡策略会退化为服务本身的负载均衡策略（轮训、本地最小请求数、随机、一致性hash等）。

配置如下：

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `lb_type`        | string          | 选填              | endpoint    | 负载均衡类型，可选`endpoint`,`cluster` |
| `lb_policy`      | string          | 必填              |             | 负载均衡策略类型    |
| `lb_config`      | object          | 必填              |             | 当前负载均衡策略类型的配置    |

`lb_type` 为 `endpoint` 时支持的负载均衡策略包括：

- `global_least_request`: 基于redis实现的全局最小请求数负载均衡
- `prefix_cache`: 基于 prompt 前缀匹配选择后端节点，如果通过前缀匹配无法匹配到节点，则通过全局最小请求数进行服务节点的选择
- `endpoint_metrics`: 基于 llm 服务暴露的 metrics 进行负载均衡

`lb_type` 为 `cluster` 时支持的负载均衡策略包括：
- `cluster_metrics`: 基于网关统计的不同service的指标进行服务之间的负载均衡
- `cluster_hash`: 读取指定请求头做 FNV-1a 一致性 hash，将相同 key 的请求始终路由到同一 cluster，支持按权重分配流量
- `edge_prefix_cache`: 面向边-网关-云协议，按请求中的块摘要链预测各云 DP 的前缀缓存命中，选命中最多者，并用云侧回传的真实命中校正索引
# 全局最小请求数
## 功能说明

```mermaid
sequenceDiagram
	participant C as Client
	participant H as Higress
	participant R as Redis
	participant H1 as Host1
	participant H2 as Host2

	C ->> H: 发起请求
	H ->> R: 获取 host ongoing 请求数
	R ->> H: 返回结果
	H ->> R: 根据结果选择当前请求数最小的host，计数+1
	R ->> H: 返回结果
	H ->> H1: 绕过service原本的负载均衡策略，转发请求到对应host
	H1 ->> H: 返回响应
	H ->> R: host计数-1
	H ->> C: 返回响应
```

## 配置说明

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `serviceFQDN`      | string          | 必填              |             | redis 服务的FQDN，例如: `redis.dns`    |
| `servicePort`      | int             | 必填              |             | redis 服务的port                      |
| `username`         | string          | 必填              |             | redis 用户名                         |
| `password`         | string          | 选填              | 空          | redis 密码                           |
| `timeout`          | int             | 选填              | 3000ms      | redis 请求超时时间                    |
| `database`         | int             | 选填              | 0           | redis 数据库序号                      |

## 配置示例

```yaml
lb_type: endpoint
lb_policy: global_least_request
lb_config:
  serviceFQDN: redis.static
  servicePort: 6379
  username: default
  password: '123456'
```

# 前缀匹配
## 功能说明
根据 prompt 前缀匹配选择 pod，以复用 KV Cache，如果通过前缀匹配无法匹配到节点，则通过全局最小请求数进行服务节点的选择

例如以下请求被路由到了pod 1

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

那么后续具有相同前缀的请求也会被路由到 pod 1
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

## 配置说明

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `serviceFQDN`      | string          | 必填              |             | redis 服务的FQDN，例如: `redis.dns`    |
| `servicePort`      | int             | 必填              |             | redis 服务的port                      |
| `username`         | string          | 必填              |             | redis 用户名                         |
| `password`         | string          | 选填              | 空          | redis 密码                           |
| `timeout`          | int             | 选填              | 3000ms      | redis 请求超时时间                    |
| `database`         | int             | 选填              | 0           | redis 数据库序号                      |
| `redisKeyTTL`      | int             | 选填              | 1800s      | prompt 前缀对应的key的ttl             |

## 配置示例

```yaml
lb_type: endpoint
lb_policy: prefix_cache
lb_config:
  serviceFQDN: redis.static
  servicePort: 6379
  username: default
  password: '123456'
```

# 最小负载
## 功能说明
[gateway-api-inference-extension](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/README.md) 的 wasm 实现

```mermaid
sequenceDiagram
	participant C as Client
	participant H as Higress
	participant H1 as Host1
	participant H2 as Host2

	loop 定期拉取metrics
		H ->> H1: /metrics
		H1 ->> H: vllm metrics
		H ->> H2: /metrics
		H2 ->> H: vllm metrics
	end

	C ->> H: 发起请求
	H ->> H1: 根据vllm metrics选择合适的pod，绕过服务原始的lb policy直接转发
	H1 ->> H: 返回响应
	H ->> C: 返回响应
```

<!-- pod选取流程图如下：

![](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/docs/scheduler-flowchart.png) -->

## 配置说明

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `metric_policy`      | string | 必填 | | 如何使用llm暴露的metrics做负载均衡，当前支持`[default, least, most]` |
| `target_metric`      | string | 选填 | | 要使用的metric名称，`metric_policy` 取值为 `least` 或者 `most` 时生效 |
| `rate_limit`      | string | 选填 | 1 | 单个节点处理请求比例上限，取值范围0~1 |


## 配置示例

使用 [gateway-api-inference-extension](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/README.md) 中的算法

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: default
  rate_limit: 0.6 # 单个节点承载的最大请求比例
```

根据当前排队请求数进行负载均衡

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: least
  target_metric: vllm:num_requests_waiting
  rate_limit: 0.6 # 单个节点承载的最大请求比例
```

根据当前GPU中正在处理的请求数进行负载均衡

```yaml
lb_type: endpoint
lb_policy: metrics_based
lb_config:
  metric_policy: least
  target_metric: vllm:num_requests_running
  rate_limit: 0.6 # 单个节点承载的最大请求比例
```


# 跨服务负载均衡

## 配置说明

| 名称                | 数据类型         | 填写要求          | 默认值       | 描述                                 |
|--------------------|-----------------|------------------|-------------|-------------------------------------|
| `mode`      | string | 必填 | | 如何使用服务级指标做负载均衡，当前支持`[LeastBusy, LeastTotalLatency, LeastFirstTokenLatency, AdaptiveScore]` |
| `service_list`      | []string | 必填 | | 路由后端服务列表 |
| `rate_limit`      | string | 选填 | 1 | 单个服务处理请求比例上限，取值范围0~1 |
| `cluster_header` | string | 选填 | `x-higress-target-cluster` | 通过取该header的值得知需要路由到哪个后端服务 |
| `queue_size`      | int | 选填 | 100 | 根据最近的多少个请求进行观测指标的计算 |
| `ewma_beta` | float | 选填 | 0.5 | `AdaptiveScore` 中历史 EWMA 值的权重，取值范围 0~1 |
| `p2c_choices` | int | 选填 | 2 | `AdaptiveScore` 每次随机采样并比较的候选服务数，配置值不小于服务数时比较全部服务 |
| `ttft_weight` | float | 选填 | 0.7 | `AdaptiveScore` 首包延迟权重 |
| `total_latency_weight` | float | 选填 | 0.3 | `AdaptiveScore` 总响应延迟权重 |
| `error_penalty` | float | 选填 | 3.0 | `AdaptiveScore` 对插件实例启动以来累计错误率的惩罚系数 |
| `failure_cooldown_ms` | int | 选填 | 30000 | `AdaptiveScore` 请求失败后服务进入冷却的时间；未配置或为 0 时使用默认值 |
| `metrics_missing_policy` | string | 选填 | `least_busy` | `AdaptiveScore` 缺少延迟指标时的兜底策略，默认按当前并发数选择 |
| `global_inflight_enabled` | bool | 选填 | false | `AdaptiveScore` 是否使用 Redis 记录跨网关实例的全局 in-flight |
| `serviceFQDN` | string | `global_inflight_enabled=true` 时必填 | | Redis 服务的 FQDN |
| `servicePort` | int | `global_inflight_enabled=true` 时必填 | | Redis 服务的端口 |
| `username` | string | 选填 | | Redis 用户名 |
| `password` | string | 选填 | 空 | Redis 密码 |
| `database` | int | 选填 | 0 | Redis 数据库序号 |
| `global_inflight_key_prefix` | string | 选填 | `higress:adaptive_score_inflight` | 全局 in-flight 计数 Redis key 前缀，实际 key 会追加 route 和 mode |
| `global_inflight_timeout` | int | 选填 | 3000 | Redis 请求超时时间，单位毫秒；未配置或为 0 时使用默认值 |
| `global_inflight_key_ttl` | int | 选填 | 1800 | 全局 in-flight Redis key 的 TTL，单位秒；未配置或为 0 时使用默认值 |

`mode` 各取值含义如下：
- `LeastBusy`: 路由到当前并发请求数最少的服务
- `LeastTotalLatency`: 路由到当前RT最低的服务
- `LeastFirstTokenLatency`: 路由到当前首包RT最低的服务
- `AdaptiveScore`: 综合 EWMA 首包延迟、EWMA 总延迟、当前并发数和累计失败率计算分数，选择分数最低的服务；适合 LLM 后端服务延迟和负载持续波动的场景

`AdaptiveScore` 的失败率基于当前插件实例生命周期内累计的成功和失败次数计算，目前不使用时间窗口或衰减。

`AdaptiveScore` 开启 `global_inflight_enabled` 后，会使用 Redis Lua 原子完成“按本地分数和全局 in-flight 修正后的分数选择服务，并将选中服务计数 +1”。请求结束时插件会将该服务计数 -1。Redis 初始化、请求或返回异常时会降级到本地 `AdaptiveScore`，不阻断请求。

## 配置示例

```yaml
lb_type: cluster
lb_policy: cluster_metrics
lb_config:
  mode: AdaptiveScore # 策略名称
  queue_size: 100 # 统计指标时使用的最近请求数
  rate_limit: 0.6 # 单个服务承载的最大请求比例
  ewma_beta: 0.5 # 历史 EWMA 值权重
  p2c_choices: 2 # 每次比较的候选服务数
  ttft_weight: 0.7 # 首包延迟权重
  total_latency_weight: 0.3 # 总响应延迟权重
  error_penalty: 3.0 # 错误率惩罚系数
  failure_cooldown_ms: 30000 # 失败冷却时间
  global_inflight_enabled: true # 开启跨网关实例全局 in-flight
  serviceFQDN: redis.static # Redis 服务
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

# Cluster Hash（一致性 Hash 路由）

## 功能说明

读取指定请求头的值，使用 FNV-1a 一致性 hash 算法将请求路由到固定的上游集群，确保相同 hash key 的请求始终落到同一个 cluster，同时支持按百分比权重控制各 cluster 的流量分配。

需要配合 EnvoyFilter 的 `cluster_header` 机制一起使用。

## 配置说明

| 名称 | 数据类型 | 填写要求 | 默认值 | 描述 |
|------|----------|----------|--------|------|
| `clusters` | []ClusterEntry | 必填 | - | cluster 列表，所有 `weight` 之和必须为 100 |
| `hash_header` | string | 选填 | `x-mse-consumer` | 读取 hash key 的请求头名称 |
| `cluster_header` | string | 选填 | `x-higress-target-cluster` | 写入目标 cluster 的请求头名称 |

### ClusterEntry 字段

| 名称 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `cluster` | string | 是 | 上游集群名称，如 `outbound|443||llm-xxx.internal.static` |
| `weight` | int | 是 | 百分比权重，所有 cluster 的 weight 之和必须为 100 |

## 配置示例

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

若请求缺少 hash header，插件直接返回 **403**。

# 边云前缀缓存选路（edge_prefix_cache）

## 功能说明

面向边-网关-云（`edge-cloud-prefix-v1`）协议：边侧把输入切成块摘要（`ecb1:` 完整块、`ect1:` 尾块）放进 `messages`，并在请求体的 `lwd_edge_cloud` 对象里声明 `block_size` 与 `prompt_tokens`，网关按摘要链预测各云 DP 的前缀缓存命中情况，把请求路由到预测命中最多的 DP；云侧在响应头 `X-Edge-Cloud-Prefix-Hit-Blocks` 与启动帧 `edge_cloud_probe` 控制消息中回传真实命中，网关据此校正索引。

索引只记录网关观测到并被云侧确认过的摘要，因此预测是上界，可能偏高或偏低；选错只多花 prefill 时间，不影响输出正确性。

要点：

- 摘要本身已由边侧串成 HMAC 链，网关直接作为不透明 key 使用，不重新串链；
- 索引键为 `(model, block_size, digest)`，摘要不含 model，且各 DP 的 hash 粒度可能不同；
- 尾块不参与匹配与写入（云侧命中计算只用完整块）；
- 命中差距小于阈值时退回最小在途，避免为 1 块差异压垮已过载的 DP；
- 索引零命中的候选按 `explore_ratio` 概率被选中，用于填充冷启动 DP 的反馈；
- 非边云协议请求、摘要不合法、`lwd_edge_cloud` 缺失或字段非法、块数与 `lwd_edge_cloud.block_size` / `lwd_edge_cloud.prompt_tokens` 不符时，插件不改写路由，交回默认负载均衡。

配置 `serviceFQDN` / `servicePort` 后，索引改由 Redis 共享，各 worker、各网关实例看到同一份预测：

- 每个 `(model, block_size, DP)` 一个 hash，field 为摘要、value 为确认时间（毫秒），key 形如 `higress:edge_prefix_cache:{model|block_size}:dp`；花括号 hash tag 让同一 namespace 的各 DP 落在同一 slot，一次 Lua 就能读出全部候选的预测命中；
- 读发生在请求体阶段（请求暂停，等一次 Redis RTT）；调用失败或处于熔断窗口时退回本进程内存索引，行为与不配 Redis 时一致；
- 反馈在流结束时写回 Redis（确认前 `hit` 块、截断预测过高的尾部、续期 TTL），不占用响应路径。

两种工作方式：`lb_type: cluster` 配合 EnvoyFilter 的 `cluster_header` 机制使用（与 `cluster_hash` 相同），适合各云 DP 已是独立服务（cluster）的部署；`lb_type: endpoint` 要求各云 DP 是路由所指同一个服务的多个地址，插件通过 `SetUpstreamOverrideHost` 选地址，只需插件配置和一条路由，无需 EnvoyFilter，此时 path 不会被改写，路由的 path 应直接写成 `/v1/chat/completions`。

## 配置说明

| 名称 | 数据类型 | 填写要求 | 默认值 | 描述 |
| --- | --- | --- | --- | --- |
| `clusters` | []ClusterEntry | `lb_type: cluster` 必填 | - | 候选上游列表，每个云 DP 一个 cluster |
| `endpoints` | []string | 选填 | - | `lb_type: endpoint` 时的候选地址列表（`ip:port`）；不填则使用路由所指服务当前健康的全部地址 |
| `cluster_header` | string | 选填 | `x-higress-target-cluster` | 写入目标 cluster 的请求头名称 |
| `accepted_protocols` | []string | 选填 | `["edge-cloud-prefix-v1"]` | 参与选路的协议版本，多模态可加 `edge-cloud-prefix-v2` |
| `min_hit_gap_blocks` | int | 选填 | 1 | 命中差距低于该值时按负载选择 |
| `min_hit_gap_ratio` | float | 选填 | 0.05 | 命中差距占块数比例低于该值时按负载选择 |
| `explore_ratio` | float | 选填 | 0 | 选中索引无记录候选的概率 |
| `rate_limit` | float | 选填 | 1.0 | 单个 cluster 承载的请求比例上限（含等号）；`>= 1.0` 表示不限。配小于 1 的值会主动排除占比高的云，等于牺牲「同前缀稳定」换均衡 |
| `failure_cooldown_ms` | int | 选填 | 30000 | 请求失败后 cluster 进入冷却的时间 |
| `correct_min_gap_blocks` | int | 选填 | 2 | 预测高于实际达到该块数才截断索引 |
| `correct_min_gap_ratio` | float | 选填 | 0.1 | 预测高于实际达到该比例才截断索引 |
| `max_first_frame_bytes` | int | 选填 | 65536 | 解析启动帧的有界缓冲上限 |
| `rewrite_path` | string | 选填 | - | 边云请求改写后的 path，需以 `/` 开头；云侧监听器只提供 `POST /v1/chat/completions`。改写在请求体阶段执行，路由 path 可以自定义 |
| `allow_unknown_endpoints` | bool | 选填 | false | `lb_type: endpoint` 时允许使用不在路由所指服务里的地址（两个云是独立 service 时用）。Envoy 会在 cluster 里查不到该地址时返回 503 `upstream_host_not_found` |
| `fallback` | string | 选填 | `prefix_hash` | 命中无法区分时的兜底：`least_inflight`（最少在途，并列随机）或 `prefix_hash`（按摘要链 hash 固定到同一个云，避免同前缀分散导致各云重复 prefill） |
| `load_guard_delta` | int | 选填 | -1 | `prefix_hash` 兜底下，选中的云比最闲的云多出的在途请求数超过该值时让位；负数表示关闭护栏 |
| `debug_log_candidates` | bool | 选填 | false | 把候选地址、选中结果和命中反馈以 warning 级别打印，便于在默认日志级别下排查 |
| `serviceFQDN` | string | 选填 | - | Redis 服务 FQDN（如 `redis.static`），与 `servicePort` 同时配置后启用共享索引 |
| `servicePort` | int | 选填 | - | Redis 服务在网关里的**服务端口**：它决定 cluster 名 `outbound|<端口>||<FQDN>`，必须与服务来源里该服务的端口一致（控制台创建的固定地址服务固定为 80）。Redis 的真实端口写在服务来源的地址里 |
| `username` | string | 选填 | 空 | Redis 用户名 |
| `password` | string | 选填 | 空 | Redis 密码 |
| `database` | int | 选填 | 0 | Redis 数据库序号 |
| `timeout` | int | 选填 | 100 | Redis 调用超时（毫秒）；读在请求暂停期间执行，预算按请求延迟算 |
| `redisKeyTTL` | int | 选填 | 1800 | 索引 key 的 TTL（秒），每次写入续期 |
| `redis_key_prefix` | string | 选填 | `higress:edge_prefix_cache` | 索引 key 前缀，不得包含 `{` 或 `}` |
| `redis_circuit_break_ms` | int | 选填 | 5000 | 一次 Redis 调用失败后暂停使用共享索引的时间 |
| `redis_enabled` | bool | 选填 | 配了服务即为 true | 显式关闭共享索引，退回进程内存索引 |
| `metrics_enabled` | bool | 选填 | true | 是否上报 Envoy 自定义指标（见「指标与告警」）；关闭只影响观测，不影响选路 |
| `warn_interval_ms` | int | 选填 | 10000 | 同类告警日志的最小间隔，`0` 表示每次都打印；计数器不受节流影响 |

### ClusterEntry 字段

| 名称 | 类型 | 填写要求 | 描述 |
| --- | --- | --- | --- |
| `cluster` | string | 必填 | 上游集群名称 |
| `capacity_blocks` | int | 选填 | 该 DP 的索引容量（块条目数），默认 31250 |

## 配置示例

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

候选 cluster 必须与边侧 topology 中的 `(cloud_id, dp_idx)` 一一对应，否则边侧会因启动帧身份校验失败而拒绝该请求。

endpoint 模式（两个云是同一个服务的两个地址）：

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

配置了 `endpoints` 时只在其中当前健康的地址里选择；全部不可用时退回服务默认的负载均衡。

共享索引（两个云共用一份网关侧索引）：

```yaml
lb_type: endpoint
lb_policy: edge_prefix_cache
lb_config:
  endpoints:
    - "76.76.26.18:9333"
    - "76.76.26.18:9433"
  serviceFQDN: redis.static
  servicePort: 80          # 与服务来源里该服务的端口一致（控制台固定地址服务为 80）
  timeout: 100
  redisKeyTTL: 1800
```

Redis 服务必须在网关里有同名 cluster：固定地址服务 `redis`（服务端口 80、地址 `<redis-ip>:6379`）对应 `outbound|80||redis.static`，此时配 `serviceFQDN: redis.static` + `servicePort: 80`；Redis 的真实端口由服务来源里的地址决定，与 `servicePort` 无关。不配置 `serviceFQDN` / `servicePort` 时索引只存在于插件进程内存，各 worker 各自一份。

## 指标与告警

指标通过 proxy-wasm 的 metric host call 上报为 Envoy 自定义指标。`localhost:15000/stats` 里指标名带 `wasmcustom.` 前缀（如 `wasmcustom.edge_prefix_cache.requests_total`），`localhost:15000/stats/prometheus` 里导出为 `edge_prefix_cache_requests_total`（`.` 换成 `_`），告警表达式按后者写。指标名里的 `<target>` 是候选地址或 cluster 名，非法字符替换为 `_`，超长时截断并追加哈希。

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `edge_prefix_cache.requests_total` | counter | 参与选路的边云请求数 |
| `edge_prefix_cache.selected.<target>_total` | counter | 选中该候选的次数 |
| `edge_prefix_cache.inflight.<target>` | gauge | 该候选当前在途请求数（插件视角） |
| `edge_prefix_cache.predicted_hit_blocks_total` | counter | 选路时预测命中的块数总和 |
| `edge_prefix_cache.actual_hit_blocks_total` | counter | 云侧回传的真实命中块数总和 |
| `edge_prefix_cache.actual_hit_blocks` | histogram | 单请求真实命中块数分布 |
| `edge_prefix_cache.feedback_total` | counter | 收到命中反馈的请求数 |
| `edge_prefix_cache.feedback_missing_total` | counter | 2xx 但没有任何命中反馈的请求数 |
| `edge_prefix_cache.fallback_total` | counter | 命中无法区分、走兜底策略的次数 |
| `edge_prefix_cache.index_truncated_blocks_total` | counter | 因预测高于实际而从索引删除的块数 |
| `edge_prefix_cache.upstream_failure_total` | counter | 上游非 2xx 触发冷却的次数 |
| `edge_prefix_cache.redis_read_total` | counter | 共享索引读成功次数 |
| `edge_prefix_cache.redis_fallback_total` | counter | 共享索引读失败、退回本地索引的次数 |
| `edge_prefix_cache.redis_write_total` | counter | 共享索引写成功次数 |
| `edge_prefix_cache.redis_error_total` | counter | 共享索引读写失败次数（会触发熔断） |

指标不可用（网关未实现 metric host call 或拒绝某个名字）时只记一条 warning 并停止该项记录，不影响选路。

告警日志（同类按 `warn_interval_ms` 节流）：

- `no hit feedback from target=... status=...`：云侧没有回传命中，索引无法校正；
- `target ... failed, cooling down for ...ms`：上游失败进入冷却；
- `redis read/write failed, using the local index for the next ...ms`：共享索引熔断。

可直接用的告警表达式（指标名以 `/stats/prometheus` 实际导出为准，Envoy 会把 `.` 换成 `_`）：

```promql
# 命中反馈缺失比例
rate(edge_prefix_cache_feedback_missing_total[5m]) / rate(edge_prefix_cache_requests_total[5m]) > 0.1
# 预测长期高于实际（索引漂移）
rate(edge_prefix_cache_predicted_hit_blocks_total[5m]) / rate(edge_prefix_cache_actual_hit_blocks_total[5m]) > 1.5
# 共享索引不可用
rate(edge_prefix_cache_redis_error_total[5m]) > 0
# 上游失败
rate(edge_prefix_cache_upstream_failure_total[5m]) > 0
```
