# K8s Ops MCP Server

Kubernetes 运维助手 MCP 服务器，基于 Go MCP SDK 实现。提供 Pod 管理、日志查询、事件查看、Pod 诊断、扩缩容、Prometheus 查询和 Alertmanager 告警等工具。

## 功能概览

| 工具 | 说明 | 是否需要确认 |
|------|------|:---:|
| `list_pods` | 获取 Pod 列表及状态摘要 | ❌ |
| `get_logs` | 获取容器日志 | ❌ |
| `get_events` | 查看 K8s 事件 | ❌ |
| `diagnose_pod` | Pod 综合诊断（状态+事件+日志+建议） | ❌ |
| `scale_deployment` | 扩缩容 Deployment | ✅ 需要 `confirm=true` |
| `query_prometheus` | 执行 PromQL 查询 | ❌ |
| `get_alerts` | 获取 Alertmanager 告警 | ❌ |

所有工具均支持 `cluster` 参数以指定目标集群。

## 快速开始

### 编译

```bash
cd k8s-ops-mcp
go build -o k8s-ops-mcp .
```

### 环境变量

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `KUBECONFIG` | kubeconfig 文件路径 | `~/.kube/config` |
| `K8S_OPS_PROMETHEUS_URL` | Prometheus 服务地址 | 无（需手动传参或设置） |
| `K8S_OPS_ALERTMANAGER_URL` | Alertmanager 服务地址 | 无（需手动传参或设置） |

### 客户端配置示例

#### Claude Desktop (stdio)

编辑 `claude_desktop_config.json`：

```json
{
  "mcpServers": {
    "k8s-ops": {
      "command": "/path/to/k8s-ops-mcp",
      "env": {
        "KUBECONFIG": "/home/user/.kube/config",
        "K8S_OPS_PROMETHEUS_URL": "http://prometheus.monitoring:9090",
        "K8S_OPS_ALERTMANAGER_URL": "http://alertmanager.monitoring:9093"
      }
    }
  }
}
```

#### Claude Code (CLI)

在项目 `.claude/settings.json` 中：

```json
{
  "mcpServers": {
    "k8s-ops": {
      "command": "/path/to/k8s-ops-mcp",
      "env": {
        "KUBECONFIG": "/home/user/.kube/config",
        "K8S_OPS_PROMETHEUS_URL": "http://prometheus.monitoring:9090",
        "K8S_OPS_ALERTMANAGER_URL": "http://alertmanager.monitoring:9093"
      }
    }
  }
}
```

#### Cursor / VS Code (MCP)

在 `.cursor/mcp.json` 或 VS Code MCP 设置中：

```json
{
  "mcpServers": {
    "k8s-ops": {
      "command": "/path/to/k8s-ops-mcp",
      "env": {
        "KUBECONFIG": "/home/user/.kube/config",
        "K8S_OPS_PROMETHEUS_URL": "http://prometheus.monitoring:9090"
      }
    }
  }
}
```

---

## K8s 异常排错方法论

### 核心原则

K8s 排错的关键是 **逐层剥离、由外到内**：先确认集群/节点/网络基础设施正常，再排查工作负载和业务逻辑。始终以**客观证据（指标、日志、事件）**驱动，而非猜测。

### 排错分层架构（自底向上）

```
┌──────────────────────────────┐
│  5. 应用层（业务逻辑、代码）    │  ← 最后排查
├──────────────────────────────┤
│  4. Pod/容器层（启动、资源）    │
├──────────────────────────────┤
│  3. Workload层（Deploy/STS）  │
├──────────────────────────────┤
│  2. Service/网络层           │
├──────────────────────────────┤
│  1. 集群/节点层              │  ← 最先排查
└──────────────────────────────┘
```

### 标准排错步骤

#### Step 1: 确认问题三要素

- **对象**：哪个命名空间？哪个工作负载 / Pod / 节点？
- **时间窗**：从什么时候开始异常？持续多久？
- **现象**：Pod 起不来？请求超时？错误率上升？CPU 飚高？

问题不明确 → 先查集群整体健康度和异常事件。

#### Step 2: 集群层 — 快速健康检查

```bash
# 节点状态
kubectl get nodes -o wide
kubectl describe node <node-name>

# 集群关键组件状态
kubectl get pods -n kube-system
kubectl get events --all-namespaces --sort-by='.lastTimestamp'
```

| 现象 | 可能原因 |
|------|----------|
| Node NotReady | kubelet 异常、磁盘压力、网络断开 |
| DiskPressure | 节点磁盘使用率 > 85% |
| MemoryPressure | 节点内存不足 |
| PIDPressure | 节点 PID 耗尽 |

#### Step 3: 节点层 — 主机资源排查

对异常节点：

```bash
# SSH 到节点查看资源
top / free -m / df -h
dmesg -T | tail -50          # 内核日志（OOM/软锁）
systemctl status kubelet     # kubelet 状态
journalctl -u kubelet -n 50  # kubelet 日志
```

关键 Prometheus 指标：
- `node_cpu_usage_ratio`
- `node_memory_MemAvailable_bytes`
- `node_filesystem_avail_bytes{mountpoint="/"}`
- `node_network_receive_errors_total`

#### Step 4: Workload 层 — Pod & 控制器排查

```bash
# Pod 状态概览
kubectl get pods -n <ns> -o wide

# Pod 详情
kubectl describe pod <pod-name> -n <ns>        # 看 Events

# Pod 日志
kubectl logs <pod-name> -n <ns>                # 业务日志
kubectl logs <pod-name> -n <ns> --previous     # 前一个实例日志（CrashLoopBackOff 时）
```

**Pod 状态与根因对照：**

| Pod 状态 | 常见根因 |
|----------|----------|
| Pending | 资源不足（CPU/内存/GPU）、PVC 未就绪、节点亲和性不满足 |
| ContainerCreating | 镜像拉取慢/失败（ImagePullBackOff）、存储挂载超时 |
| CrashLoopBackOff | 启动命令失败、健康检查不通过（Liveness）、配置错误 |
| ImagePullBackOff | 镜像不存在、仓库认证失败、仓库限流 |
| RunContainerError | 容器运行时问题、配置卷权限 |
| OOMKilled | 内存超限（limits） |
| Error | 进程退出码非0 |

**使用 MCP 工具排错：**
```
diagnose_pod(podName="api-7d9f8c6b5-x2k4j", namespace="production")
```

#### Step 5: 网络层 — Service & Ingress

```bash
# Service 端点
kubectl get svc -n <ns>
kubectl get endpoints <svc-name> -n <ns>       # Endpoints 是否有 Pod IP

# DNS 解析诊断
kubectl run -it --rm dns-test --image=busybox -- nslookup <svc-name>.<ns>

# Ingress 路由
kubectl get ingress -n <ns>
kubectl describe ingress <ingress-name> -n <ns>
```

典型排查路径：
- Endpoints 为空 → Pod 未就绪或 Selector 不匹配
- Service 通但 Ingress 不通 → Ingress 控制器或 TLS 配置问题
- 跨命名空间不通 → NetworkPolicy 拦截

#### Step 6: 存储层 — PVC/PV

```bash
kubectl get pvc -n <ns>
kubectl get pv
kubectl describe pvc <pvc-name> -n <ns>
```

常见：Pending 状态 → StorageClass 缺失或底层存储故障。

#### Step 7: 应用层 — 业务指标 & Trace

**使用 MCP 工具查询指标：**
```
query_prometheus(query="sum(rate(container_cpu_usage_seconds_total{namespace='production'}[5m])) by (pod)")
query_prometheus(query="container_memory_working_set_bytes{namespace='production'}")
```

### 常用 PromQL 速查

| 场景 | PromQL |
|------|--------|
| Pod CPU 使用率 | `sum(rate(container_cpu_usage_seconds_total{namespace="<ns>", pod=~"<deploy>-.*"}[5m])) by (pod)` |
| Pod 内存使用 | `container_memory_working_set_bytes{namespace="<ns>", pod=~"<deploy>-.*"}` |
| Pod OOM | `kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}` |
| 节点内存可用 | `node_memory_MemAvailable_bytes / node_memory_MemTotal_bytes` |
| 节点磁盘使用率 | `(1 - node_filesystem_avail_bytes{mountpoint="/"} / node_filesystem_size_bytes{mountpoint="/"}) * 100` |

### 常见场景排查路线图

**场景 A: Pod 起不来 / CrashLoopBackOff**
```
get_events → get_logs(previous=true) → 资源 Limits → 健康检查配置 → 启动命令/入口
```

**场景 B: 请求超时 / 502**
```
get_events → Service Endpoints → Pod 就绪状态 → 容器内端口监听 → get_logs → query_prometheus
```

**场景 C: 节点 NotReady**
```
get_events(involvedObjectKind="Node") → kubelet 日志 → 磁盘/内存/PID 压力 → 网络连通 → 容器运行时
```

**场景 D: 偶发性延迟抖动**
```
get_alerts → query_prometheus(Node 资源) → 同节点 Pod 干扰 → 磁盘 IO 竞争 → 网络带宽争用
```

### 一句话总结

> **先集群，后节点，再 Pod，次网络，终应用。Events 永远是第一入口，日志/指标/Trace 是定案依据。**

---

## 多集群支持

服务器从 kubeconfig 中加载所有 context，每个工具都支持 `cluster` 参数：

```
# 使用当前 context
list_pods(namespace="production")

# 指定集群
list_pods(namespace="production", cluster="prod-cluster-2")
```

## 确认机制

扩缩容等破坏性操作需要设置 `confirm=true`：

```
# 预览模式（不会实际执行）
scale_deployment(deploymentName="api", replicas=5, confirm=false)

# 执行模式
scale_deployment(deploymentName="api", namespace="production", replicas=5, confirm=true)
```

## License

MIT
