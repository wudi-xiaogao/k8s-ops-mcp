// k8s-ops-mcp 是一个 MCP 服务器，提供 Kubernetes 运维操作工具，
// 用于 AI 驱动的故障排查和集群管理。
//
// 暴露的工具列表：
//   - list_pods       — 获取 Pod 列表及状态摘要
//   - get_logs        — 获取容器日志
//   - get_events      — 查看 Kubernetes 事件
//   - diagnose_pod    — Pod 综合诊断
//   - scale_deployment — 扩缩容 Deployment（需 confirm=true）
//   - query_prometheus — 执行 PromQL 查询
//   - get_alerts       — 获取 Alertmanager 正在触发的告警
//
// 所有工具均支持 "cluster" 参数以实现多集群操作。
// 破坏性操作需要显式确认。
package main

import (
	"context"
	"log"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example/k8s-ops-mcp/cluster"
	"github.com/example/k8s-ops-mcp/tools"
)

func main() {
	// 初始化多集群 Kubernetes 客户端管理器
	mgr, err := cluster.NewManager()
	if err != nil {
		log.Fatalf("初始化集群管理器失败: %v", err)
	}
	tools.SetManager(mgr)

	// 创建 MCP 服务器
	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "k8s-ops-mcp",
			Version: "1.0.0",
		},
		&mcp.ServerOptions{
			Instructions: `Kubernetes 运维助手 MCP 服务器

可用工具:
  - list_pods:        获取 Pod 列表（状态、重启次数、节点信息）
  - get_logs:         获取容器日志（支持 previous 参数查看 CrashLoopBackOff）
  - get_events:       查看 Kubernetes 事件（排查问题首选！）
  - diagnose_pod:     Pod 综合诊断：状态 + 事件 + 日志 + 建议
  - scale_deployment: 扩缩容 Deployment（需 confirm=true）
  - query_prometheus: 执行 PromQL 查询
  - get_alerts:       获取 Alertmanager 正在触发的告警

排错方法论（由底向上）:
  1. 集群/节点层 — 检查集群健康状态、节点状态
  2. Service/网络层 — 验证 Service 端点、Ingress、DNS
  3. Workload层 — 检查 Deployment/STS、Pod 状态
  4. Pod/容器层 — 检查容器状态、资源限制
  5. 应用层 — 分析日志、指标、链路追踪

核心原则：事件优先，日志/指标为证。

所有工具均支持 "cluster" 参数以指定目标 kubeconfig context。
可用集群: ` + joinStrings(mgr.Contexts()),
		},
	)

	// ----------------------------------------------------------------
	// 注册工具
	// ----------------------------------------------------------------

	// 1. list_pods — 获取 Pod 列表
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_pods",
		Description: `获取指定命名空间中的 Pod 列表及状态摘要。

排查工作负载问题时建议首先使用此工具，可一目了然地查看 Pod 名称、状态、重启次数、就绪容器数和所在节点。

排错提示：关注 Pending（资源不足）、CrashLoopBackOff（应用崩溃）、ImagePullBackOff（镜像问题）、OOMKilled（内存超限）。`,
	}, tools.ListPods)

	// 2. get_logs — 获取容器日志
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_logs",
		Description: `获取 Pod 的容器日志。

CrashLoopBackOff 和应用层排错的核心工具。设置 previous=true 可查看上一个已终止容器实例的日志。

示例:
  - get_logs(podName="api-xyz", tailLines=200) — 最近 200 行日志
  - get_logs(podName="api-xyz", previous=true) — 上一个崩溃实例的日志
  - get_logs(podName="api-xyz", sinceTime="5m") — 最近 5 分钟的日志`,
	}, tools.GetLogs)

	// 3. get_events — 查看 K8s 事件
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_events",
		Description: `获取 Kubernetes 事件，按最近时间排序。

事件永远是排查 K8s 问题的第一入口！它们能揭示：
  - 镜像拉取失败（ImagePullBackOff）
  - 调度失败（Insufficient cpu/memory）
  - OOM Kill
  - 存储挂载错误
  - 健康检查失败

示例: get_events(namespace="production", involvedObjectKind="Pod", involvedObjectName="api-xyz")`,
	}, tools.GetEvents)

	// 4. diagnose_pod — Pod 综合诊断
	mcp.AddTool(server, &mcp.Tool{
		Name:        "diagnose_pod",
		Description: `对问题 Pod 执行全面诊断。

自动收集：
  1. Pod 状态和容器状态（Waiting/Terminated/Reason）
  2. 相关的 Kubernetes 事件
  3. 容器日志（CrashLoopBackOff 时包含上一个实例日志）
  4. 基于发现的可操作建议

实现 K8s 排错方法论：
  事件 → 日志 → 资源限制 → 健康检查 → 配置

示例: diagnose_pod(podName="api-7d9f8c6b5-x2k4j", namespace="production")`,
	}, tools.DiagnosePod)

	// 5. scale_deployment — 扩缩容（需要确认）
	mcp.AddTool(server, &mcp.Tool{
		Name:        "scale_deployment",
		Description: `将 Deployment 扩缩容到指定副本数。

⚠️ 破坏性操作："confirm" 参数必须为 true 才会执行变更。
如果 confirm=false 或未设置，工具仅返回预览信息，不会修改集群。

此确认机制防止 LLM 驱动的误操作。
确认前务必核实 Deployment 名称、命名空间和目标副本数。

示例（预览）:  scale_deployment(deploymentName="api", replicas=5, confirm=false)
示例（执行）:  scale_deployment(deploymentName="api", namespace="prod", replicas=5, confirm=true)`,
	}, tools.ScaleDeployment)

	// 6. query_prometheus — 查询 Prometheus
	mcp.AddTool(server, &mcp.Tool{
		Name:        "query_prometheus",
		Description: `对 Prometheus 服务器执行 PromQL 查询。

常用排错查询：
  - Pod CPU:  sum(rate(container_cpu_usage_seconds_total{namespace="ns"}[5m])) by (pod)
  - Pod 内存: container_memory_working_set_bytes{namespace="ns"}
  - OOM 事件: kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}
  - 节点磁盘: (1 - node_filesystem_avail_bytes{mountpoint="/"} / node_filesystem_size_bytes) * 100
  - 节点内存: node_memory_MemAvailable_bytes / node_memory_MemTotal_bytes

需要 K8S_OPS_PROMETHEUS_URL 环境变量或 prometheusURL 参数。

示例: query_prometheus(query="up{namespace='production'}")`,
	}, tools.QueryPrometheus)

	// 7. get_alerts — 获取 Alertmanager 告警
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_alerts",
		Description: `从 Alertmanager 获取正在触发的告警。

返回按严重级别排序的告警列表（critical 优先）。在深入排查具体问题前，
使用此工具了解当前告警全貌。

支持按严重级别（critical/warning）或标签子串筛选。

需要 K8S_OPS_ALERTMANAGER_URL 环境变量或 alertmanagerURL 参数。

示例: get_alerts(severity="critical")`,
	}, tools.GetAlerts)

	// ----------------------------------------------------------------
	// 启动 stdio 传输层的服务器
	// ----------------------------------------------------------------
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Printf("服务器启动失败: %v", err)
		os.Exit(1)
	}
}

// joinStrings 将字符串切片以 ", " 连接，用于 Instructions 模板。
func joinStrings(ss []string) string {
	result := ""
	for i, s := range ss {
		if i > 0 {
			result += ", "
		}
		result += s
	}
	return result
}
