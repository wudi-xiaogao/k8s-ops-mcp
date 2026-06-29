// Package tools 实现 Kubernetes 运维操作的 MCP 工具处理器。
//
// 每个工具处理器遵循 go-sdk 的 ToolHandlerFor 签名:
//
//	func(ctx, req, In) (*CallToolResult, Out, error)
//
// 所有工具均接受可选的 "cluster" 参数以指定目标 kubeconfig context。
// 破坏性操作（scale_deployment）需要 "confirm" 布尔值以防止误操作。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/example/k8s-ops-mcp/cluster"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// -------------------------------------------------------------------
// 公共辅助函数与类型
// -------------------------------------------------------------------

// mgr 是包级别的集群管理器，由 main 函数初始化。
var mgr *cluster.Manager

// SetManager 设置包级别的集群管理器，在 main 中调用一次。
func SetManager(m *cluster.Manager) {
	mgr = m
}

// clientFor 返回指定集群名称的 Kubernetes 客户端。
func clientFor(clusterName string) (kubernetes.Interface, error) {
	if mgr == nil {
		return nil, fmt.Errorf("集群管理器未初始化")
	}
	return mgr.Client(clusterName)
}

// clusterHint 返回目标集群的人类可读提示文本。
func clusterHint(clusterName string) string {
	if clusterName == "" {
		return fmt.Sprintf(" (集群: %s)", mgr.CurrentContext())
	}
	return fmt.Sprintf(" (集群: %s)", clusterName)
}

// textResult 便捷函数：返回单个文本内容块的工具结果。
func textResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: msg},
		},
	}
}

// errorResult 返回一个标记为错误的工具结果，用于向 LLM 报告执行失败。
func errorResult(msg string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: msg},
		},
	}
	res.SetError(fmt.Errorf("%s", msg))
	return res
}

// -------------------------------------------------------------------
// 1. list_pods — 获取 Pod 列表
// -------------------------------------------------------------------

// ListPodsArgs 定义 list_pods 工具的输入参数。
type ListPodsArgs struct {
	// Namespace 指定要列出 Pod 的命名空间，默认为 "default"，使用 "_all_" 列出所有命名空间。
	Namespace string `json:"namespace" jsonschema:"namespace to list pods in, default=default, use '_all_' for all namespaces"`
	// LabelSelector 按标签筛选 Pod（例如 "app=nginx,tier=frontend"）。
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"optional label selector, e.g. 'app=nginx'"`
	// FieldSelector 按字段筛选 Pod（例如 "status.phase=Running"）。
	FieldSelector string `json:"fieldSelector,omitempty" jsonschema:"optional field selector, e.g. 'status.phase=Running'"`
	// Cluster 选择 kubeconfig context，默认使用当前 context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// ListPodsOutput 定义 list_pods 工具的结构化输出。
type ListPodsOutput struct {
	Cluster   string       `json:"cluster"`
	Namespace string       `json:"namespace"`
	Count     int          `json:"count"`
	Pods      []PodSummary `json:"pods"`
}

// PodSummary 是 Pod 的精简摘要，用于工具输出。
type PodSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
	Restarts  int32  `json:"restarts"`
	Node      string `json:"node"`
	Ready     string `json:"ready"`
	Age       string `json:"age"`
}

// ListPods 返回指定命名空间中 Pod 的摘要列表。
//
// 这是了解工作负载状态的首要工具。
// 排查问题时建议首先使用此工具——可一目了然地发现
// Pending、CrashLoopBackOff 或被驱逐的 Pod。
//
// 排错提示：
//   - Pending → 资源不足
//   - CrashLoopBackOff → 应用崩溃
//   - ImagePullBackOff → 镜像问题
//   - OOMKilled → 内存超限
//
// 示例: list_pods(namespace="production", labelSelector="app=api")
func ListPods(ctx context.Context, req *mcp.CallToolRequest, args ListPodsArgs) (*mcp.CallToolResult, ListPodsOutput, error) {
	client, err := clientFor(args.Cluster)
	if err != nil {
		return errorResult(err.Error()), ListPodsOutput{}, nil
	}

	ns := args.Namespace
	if ns == "" {
		ns = "default"
	}

	// 构建列表查询选项
	listOpts := metav1.ListOptions{
		LabelSelector: args.LabelSelector,
		FieldSelector: args.FieldSelector,
	}

	var pods *corev1.PodList
	if ns == "_all_" {
		// 跨所有命名空间查询
		pods, err = client.CoreV1().Pods("").List(ctx, listOpts)
	} else {
		pods, err = client.CoreV1().Pods(ns).List(ctx, listOpts)
	}
	if err != nil {
		return errorResult(fmt.Sprintf("列出 Pod 失败: %v", err)), ListPodsOutput{}, nil
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	out := ListPodsOutput{
		Cluster:   clusterName,
		Namespace: ns,
		Count:     len(pods.Items),
		Pods:      make([]PodSummary, 0, len(pods.Items)),
	}

	// 遍历所有 Pod，汇总状态信息
	for _, p := range pods.Items {
		restarts := int32(0)
		readyCount := 0
		totalContainers := len(p.Status.ContainerStatuses)
		for _, cs := range p.Status.ContainerStatuses {
			restarts += cs.RestartCount
			if cs.Ready {
				readyCount++
			}
		}
		out.Pods = append(out.Pods, PodSummary{
			Name:      p.Name,
			Namespace: p.Namespace,
			Status:    string(p.Status.Phase),
			Restarts:  restarts,
			Node:      p.Spec.NodeName,
			Ready:     fmt.Sprintf("%d/%d", readyCount, totalContainers),
			Age:       formatAge(p.CreationTimestamp.Time),
		})
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	return textResult(string(b)), out, nil
}

// -------------------------------------------------------------------
// 2. get_logs — 获取容器日志
// -------------------------------------------------------------------

// GetLogsArgs 定义 get_logs 工具的输入参数。
type GetLogsArgs struct {
	// PodName 指定 Pod 名称（必填）。
	PodName string `json:"podName" jsonschema:"name of the pod"`
	// Namespace 指定 Pod 所在命名空间，默认为 "default"。
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace of the pod, default=default"`
	// Container 指定容器名称，多容器 Pod 时必填。
	Container string `json:"container,omitempty" jsonschema:"container name (required for multi-container pods)"`
	// TailLines 返回日志的末尾行数，默认 100 行。
	TailLines *int64 `json:"tailLines,omitempty" jsonschema:"number of tail lines to return, default=100"`
	// Previous 为 true 时返回上一个已终止容器的日志（适用于 CrashLoopBackOff）。
	Previous bool `json:"previous,omitempty" jsonschema:"return previous terminated container logs (for CrashLoopBackOff)"`
	// SinceTime 指定日志回溯时长（例如 "5m"、"1h"）。
	SinceTime string `json:"sinceTime,omitempty" jsonschema:"duration to look back, e.g. '5m', '1h'"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// GetLogsOutput 定义 get_logs 工具的结构化输出。
type GetLogsOutput struct {
	Cluster   string `json:"cluster"`
	PodName   string `json:"podName"`
	Namespace string `json:"namespace"`
	Container string `json:"container,omitempty"`
	Logs      string `json:"logs"`
}

// GetLogs 从 Pod 中获取容器日志。
//
// 当 Pod 处于 CrashLoopBackOff、Error 状态，或排查应用层问题时使用此工具。
// 设置 previous=true 可查看上一个已终止容器实例的日志。
//
// 示例:
//
//	get_logs(podName="api-7d9f8c6b5-x2k4j", namespace="production", tailLines=200, previous=true)
func GetLogs(ctx context.Context, req *mcp.CallToolRequest, args GetLogsArgs) (*mcp.CallToolResult, GetLogsOutput, error) {
	client, err := clientFor(args.Cluster)
	if err != nil {
		return errorResult(err.Error()), GetLogsOutput{}, nil
	}

	ns := args.Namespace
	if ns == "" {
		ns = "default"
	}

	// 设置默认尾部行数
	tailLines := int64(100)
	if args.TailLines != nil {
		tailLines = *args.TailLines
	}

	// 构建日志查询选项
	opts := &corev1.PodLogOptions{
		Container: args.Container,
		TailLines: &tailLines,
		Previous:  args.Previous,
	}

	// 解析回溯时间
	if args.SinceTime != "" {
		d, err := time.ParseDuration(args.SinceTime)
		if err != nil {
			return errorResult(fmt.Sprintf("无效的 sinceTime %q: %v", args.SinceTime, err)), GetLogsOutput{}, nil
		}
		since := metav1.NewTime(time.Now().Add(-d))
		opts.SinceTime = &since
	}

	// 通过流式接口获取日志
	reqLog := client.CoreV1().Pods(ns).GetLogs(args.PodName, opts)
	stream, err := reqLog.Stream(ctx)
	if err != nil {
		return errorResult(fmt.Sprintf("获取日志流失败: %v", err)), GetLogsOutput{}, nil
	}
	defer stream.Close()

	logBytes, err := io.ReadAll(stream)
	if err != nil {
		return errorResult(fmt.Sprintf("读取日志失败: %v", err)), GetLogsOutput{}, nil
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	out := GetLogsOutput{
		Cluster:   clusterName,
		PodName:   args.PodName,
		Namespace: ns,
		Container: args.Container,
		Logs:      string(logBytes),
	}

	return textResult(out.Logs), out, nil
}

// -------------------------------------------------------------------
// 3. get_events — 查看 K8s 事件
// -------------------------------------------------------------------

// GetEventsArgs 定义 get_events 工具的输入参数。
type GetEventsArgs struct {
	// Namespace 指定命名空间，默认为 "default"。
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace, default=default"`
	// InvolvedObjectKind 按资源类型筛选（例如 "Pod"、"Node"、"Deployment"）。
	InvolvedObjectKind string `json:"involvedObjectKind,omitempty" jsonschema:"filter by involved object kind, e.g. 'Pod','Node'"`
	// InvolvedObjectName 按资源名称筛选。
	InvolvedObjectName string `json:"involvedObjectName,omitempty" jsonschema:"filter by involved object name"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// GetEventsOutput 定义 get_events 工具的结构化输出。
type GetEventsOutput struct {
	Cluster string      `json:"cluster"`
	Count   int         `json:"count"`
	Events  []EventItem `json:"events"`
}

// EventItem 是 K8s 事件的精简表示。
type EventItem struct {
	Type     string `json:"type"`
	Reason   string `json:"reason"`
	Object   string `json:"object"`
	Message  string `json:"message"`
	Count    int32  `json:"count"`
	LastSeen string `json:"lastSeen"`
}

// GetEvents 获取 Kubernetes 事件，按最近时间排序。
//
// 事件永远是排查 K8s 问题的第一入口！
// 它们能揭示镜像拉取失败、调度问题、OOM Kill、
// 以及许多仅看日志无法发现的问题。
//
// 示例: get_events(namespace="production", involvedObjectKind="Pod", involvedObjectName="api-7d9f8c6b5-x2k4j")
func GetEvents(ctx context.Context, req *mcp.CallToolRequest, args GetEventsArgs) (*mcp.CallToolResult, GetEventsOutput, error) {
	client, err := clientFor(args.Cluster)
	if err != nil {
		return errorResult(err.Error()), GetEventsOutput{}, nil
	}

	ns := args.Namespace
	if ns == "" {
		ns = "default"
	}

	// 构建字段选择器
	listOpts := metav1.ListOptions{}
	if args.InvolvedObjectKind != "" {
		listOpts.FieldSelector += fmt.Sprintf("involvedObject.kind=%s", args.InvolvedObjectKind)
	}
	if args.InvolvedObjectName != "" {
		if listOpts.FieldSelector != "" {
			listOpts.FieldSelector += ","
		}
		listOpts.FieldSelector += fmt.Sprintf("involvedObject.name=%s", args.InvolvedObjectName)
	}

	events, err := client.CoreV1().Events(ns).List(ctx, listOpts)
	if err != nil {
		return errorResult(fmt.Sprintf("列出事件失败: %v", err)), GetEventsOutput{}, nil
	}

	// 按最后发生时间倒序排列
	sort.Slice(events.Items, func(i, j int) bool {
		ti := events.Items[i].LastTimestamp.Time
		tj := events.Items[j].LastTimestamp.Time
		return ti.After(tj)
	})

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	out := GetEventsOutput{
		Cluster: clusterName,
		Count:   len(events.Items),
		Events:  make([]EventItem, 0, len(events.Items)),
	}

	for _, e := range events.Items {
		obj := fmt.Sprintf("%s/%s", e.InvolvedObject.Kind, e.InvolvedObject.Name)
		out.Events = append(out.Events, EventItem{
			Type:     e.Type,
			Reason:   e.Reason,
			Object:   obj,
			Message:  e.Message,
			Count:    e.Count,
			LastSeen: formatAge(e.LastTimestamp.Time),
		})
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	return textResult(string(b)), out, nil
}

// -------------------------------------------------------------------
// 4. diagnose_pod — Pod 综合诊断
// -------------------------------------------------------------------

// DiagnosePodArgs 定义 diagnose_pod 工具的输入参数。
type DiagnosePodArgs struct {
	// PodName 指定要诊断的 Pod 名称（必填）。
	PodName string `json:"podName" jsonschema:"name of the pod to diagnose"`
	// Namespace 指定 Pod 所在命名空间，默认为 "default"。
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace, default=default"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// DiagnosePodOutput 定义 diagnose_pod 工具的结构化输出。
type DiagnosePodOutput struct {
	Cluster     string            `json:"cluster"`
	PodName     string            `json:"podName"`
	Namespace   string            `json:"namespace"`
	Status      string            `json:"status"`
	Diagnosis   string            `json:"diagnosis"`
	Events      []EventItem       `json:"events,omitempty"`
	Logs        string            `json:"logs,omitempty"`
	Suggestions []string          `json:"suggestions"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// DiagnosePod 对问题 Pod 执行全面诊断。
//
// 自动执行以下步骤：
//  1. 检查 Pod 状态和容器状态（Waiting/Terminated/Reason）
//  2. 收集相关的 Kubernetes 事件
//  3. 获取容器日志（CrashLoopBackOff 时包含上一个实例的日志）
//  4. 基于发现生成可操作的建议
//
// 此工具实现了 K8s 排错方法论：
// 事件 → 日志 → 资源限制 → 健康检查 → 配置
//
// 示例: diagnose_pod(podName="api-7d9f8c6b5-x2k4j", namespace="production")
func DiagnosePod(ctx context.Context, req *mcp.CallToolRequest, args DiagnosePodArgs) (*mcp.CallToolResult, DiagnosePodOutput, error) {
	client, err := clientFor(args.Cluster)
	if err != nil {
		return errorResult(err.Error()), DiagnosePodOutput{}, nil
	}

	ns := args.Namespace
	if ns == "" {
		ns = "default"
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	// 第一步：获取 Pod 详情
	pod, err := client.CoreV1().Pods(ns).Get(ctx, args.PodName, metav1.GetOptions{})
	if err != nil {
		return errorResult(fmt.Sprintf("获取 Pod 失败: %v", err)), DiagnosePodOutput{}, nil
	}

	out := DiagnosePodOutput{
		Cluster:   clusterName,
		PodName:   args.PodName,
		Namespace: ns,
		Status:    string(pod.Status.Phase),
		Labels:    pod.Labels,
	}

	var diagnosisParts []string
	var suggestions []string

	// 第二步：分析容器状态
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil {
			waitReason := cs.State.Waiting.Reason
			waitMsg := cs.State.Waiting.Message
			diagnosisParts = append(diagnosisParts,
				fmt.Sprintf("容器 %q 处于等待状态: %s — %s", cs.Name, waitReason, waitMsg))

			// 根据等待原因给出针对性建议
			switch waitReason {
			case "ImagePullBackOff", "ErrImagePull":
				suggestions = append(suggestions,
					"检查镜像名称/标签、仓库认证信息（imagePullSecrets）以及到仓库的网络连通性。")
			case "CrashLoopBackOff":
				suggestions = append(suggestions,
					"查看容器日志（previous 实例）。常见原因：启动命令错误、健康检查失败、缺少配置/密钥。")
			case "ContainerCreating":
				suggestions = append(suggestions,
					"通常由镜像拉取慢或存储挂载问题引起。查看事件获取详情。")
			case "Pending":
				suggestions = append(suggestions,
					"资源不足或没有节点满足亲和性/容忍度。检查节点资源和 PVC 状态。")
			}
		}

		if cs.State.Terminated != nil {
			termReason := cs.State.Terminated.Reason
			termExit := cs.State.Terminated.ExitCode
			diagnosisParts = append(diagnosisParts,
				fmt.Sprintf("容器 %q 已终止: 原因=%s 退出码=%d 信号=%d",
					cs.Name, termReason, termExit, cs.State.Terminated.Signal))

			if termReason == "OOMKilled" {
				suggestions = append(suggestions,
					fmt.Sprintf("容器 %q 被 OOMKill。建议增加内存限制或排查内存泄漏。", cs.Name))
			}
			if termExit != 0 {
				suggestions = append(suggestions,
					fmt.Sprintf("容器 %q 以退出码 %d 退出。请检查应用日志中的错误。", cs.Name, termExit))
			}
		}

		// 重启次数过多时给出建议
		if cs.RestartCount > 5 {
			suggestions = append(suggestions,
				fmt.Sprintf("容器 %q 已重启 %d 次。建议排查 CrashLoop 根因。", cs.Name, cs.RestartCount))
		}
	}

	// 第三步：检查 Pod 条件
	for _, cond := range pod.Status.Conditions {
		if cond.Status != corev1.ConditionTrue && cond.Type == corev1.PodScheduled {
			diagnosisParts = append(diagnosisParts,
				fmt.Sprintf("Pod 未被调度: %s — %s", cond.Reason, cond.Message))
			suggestions = append(suggestions,
				"Pod 未被调度。检查节点资源、污点/容忍度和亲和性规则。")
		}
		if cond.Status != corev1.ConditionTrue && cond.Type == corev1.PodReady {
			diagnosisParts = append(diagnosisParts,
				fmt.Sprintf("Pod 未就绪: %s — %s", cond.Reason, cond.Message))
			suggestions = append(suggestions,
				"Pod 未就绪。检查就绪探针配置和应用启动状态。")
		}
	}

	// 第四步：收集相关事件
	events, err := client.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.kind=Pod,involvedObject.name=%s", args.PodName),
	})
	if err == nil {
		sort.Slice(events.Items, func(i, j int) bool {
			return events.Items[i].LastTimestamp.Time.After(events.Items[j].LastTimestamp.Time)
		})
		for _, e := range events.Items {
			out.Events = append(out.Events, EventItem{
				Type:     e.Type,
				Reason:   e.Reason,
				Object:   fmt.Sprintf("%s/%s", e.InvolvedObject.Kind, e.InvolvedObject.Name),
				Message:  e.Message,
				Count:    e.Count,
				LastSeen: formatAge(e.LastTimestamp.Time),
			})
		}
	}

	// 第五步：获取容器日志
	tailLines := int64(100)
	logOpts := &corev1.PodLogOptions{TailLines: &tailLines}
	stream, err := client.CoreV1().Pods(ns).GetLogs(args.PodName, logOpts).Stream(ctx)
	if err == nil {
		logBytes, _ := io.ReadAll(stream)
		stream.Close()
		out.Logs = string(logBytes)
	}

	// 如果容器有重启，同时获取上一个实例的日志
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.RestartCount > 0 {
			prevOpts := &corev1.PodLogOptions{TailLines: &tailLines, Previous: true}
			prevStream, err := client.CoreV1().Pods(ns).GetLogs(args.PodName, prevOpts).Stream(ctx)
			if err == nil {
				prevBytes, _ := io.ReadAll(prevStream)
				prevStream.Close()
				out.Logs += "\n--- 上一个容器实例的日志 ---\n" + string(prevBytes)
			}
			break // 只需获取一次上一个实例的日志
		}
	}

	// 如果未发现明显问题，给出健康提示
	if len(diagnosisParts) == 0 {
		diagnosisParts = append(diagnosisParts, "Pod 看起来健康——在容器状态和条件中未发现明显问题。")
		suggestions = append(suggestions,
			"如果仍遇到问题，请检查：网络连通性、DNS 解析、上游依赖、日志中的应用级错误。")
	}

	out.Diagnosis = strings.Join(diagnosisParts, "\n")
	out.Suggestions = suggestions

	b, _ := json.MarshalIndent(out, "", "  ")
	return textResult(string(b)), out, nil
}

// -------------------------------------------------------------------
// 5. scale_deployment — 扩缩容（需要确认）
// -------------------------------------------------------------------

// ScaleDeploymentArgs 定义 scale_deployment 工具的输入参数。
type ScaleDeploymentArgs struct {
	// DeploymentName 指定要扩缩容的 Deployment 名称（必填）。
	DeploymentName string `json:"deploymentName" jsonschema:"name of the Deployment to scale"`
	// Namespace 指定 Deployment 所在命名空间，默认为 "default"。
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace, default=default"`
	// Replicas 指定目标副本数（必填，范围 0-1000）。
	Replicas int32 `json:"replicas" jsonschema:"desired number of replicas (1-1000)"`
	// Confirm 必须设置为 true 才会执行扩缩容操作，防止误操作。
	Confirm bool `json:"confirm" jsonschema:"must be true to confirm the scaling operation"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// ScaleDeploymentOutput 定义 scale_deployment 工具的结构化输出。
type ScaleDeploymentOutput struct {
	Cluster          string `json:"cluster"`
	DeploymentName   string `json:"deploymentName"`
	Namespace        string `json:"namespace"`
	PreviousReplicas int32  `json:"previousReplicas"`
	CurrentReplicas  int32  `json:"currentReplicas"`
}

// ScaleDeployment 将 Deployment 扩缩容到指定副本数。
//
// ⚠️ 这是一个破坏性操作。"confirm" 参数必须设置为 true 才会执行变更，
// 否则仅返回预览信息，不会实际修改集群状态。
//
// 此确认机制实现了 K8s 运维最佳实践：对变更操作要求显式确认，
// 防止 LLM 驱动的误操作。
//
// 示例:
//
//	scale_deployment(deploymentName="api", replicas=5, confirm=false)  # 预览
//	scale_deployment(deploymentName="api", namespace="prod", replicas=5, confirm=true)  # 执行
func ScaleDeployment(ctx context.Context, req *mcp.CallToolRequest, args ScaleDeploymentArgs) (*mcp.CallToolResult, ScaleDeploymentOutput, error) {
	client, err := clientFor(args.Cluster)
	if err != nil {
		return errorResult(err.Error()), ScaleDeploymentOutput{}, nil
	}

	ns := args.Namespace
	if ns == "" {
		ns = "default"
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	// 校验副本数范围
	if args.Replicas < 0 || args.Replicas > 1000 {
		return errorResult(fmt.Sprintf("副本数 %d 超出范围 [0, 1000]", args.Replicas)), ScaleDeploymentOutput{}, nil
	}

	// 确认机制：confirm 为 false 时仅返回预览
	if !args.Confirm {
		deploy, err := client.AppsV1().Deployments(ns).Get(ctx, args.DeploymentName, metav1.GetOptions{})
		if err != nil {
			return errorResult(fmt.Sprintf("获取 Deployment 失败: %v", err)), ScaleDeploymentOutput{}, nil
		}
		msg := fmt.Sprintf(
			"⚠️  扩缩容操作未执行。设置 confirm=true 以应用变更。\n"+
				"Deployment: %s/%s\n"+
				"当前副本数: %d → 目标副本数: %d\n"+
				"集群: %s",
			ns, args.DeploymentName, *deploy.Spec.Replicas, args.Replicas, clusterName,
		)
		return textResult(msg), ScaleDeploymentOutput{}, nil
	}

	// 获取变更前的状态
	deploy, err := client.AppsV1().Deployments(ns).Get(ctx, args.DeploymentName, metav1.GetOptions{})
	if err != nil {
		return errorResult(fmt.Sprintf("获取 Deployment 失败: %v", err)), ScaleDeploymentOutput{}, nil
	}
	previousReplicas := *deploy.Spec.Replicas

	// 执行扩缩容
	scale := deploy
	scale.Spec.Replicas = &args.Replicas
	_, err = client.AppsV1().Deployments(ns).Update(ctx, scale, metav1.UpdateOptions{})
	if err != nil {
		return errorResult(fmt.Sprintf("扩缩容失败: %v", err)), ScaleDeploymentOutput{}, nil
	}

	out := ScaleDeploymentOutput{
		Cluster:          clusterName,
		DeploymentName:   args.DeploymentName,
		Namespace:        ns,
		PreviousReplicas: previousReplicas,
		CurrentReplicas:  args.Replicas,
	}

	msg := fmt.Sprintf("✅ Deployment %s/%s 已从 %d 副本扩缩容至 %d 副本%s",
		ns, args.DeploymentName, previousReplicas, args.Replicas, clusterHint(args.Cluster))

	return textResult(msg), out, nil
}

// -------------------------------------------------------------------
// 6. query_prometheus — 查询 Prometheus
// -------------------------------------------------------------------

// QueryPrometheusArgs 定义 query_prometheus 工具的输入参数。
type QueryPrometheusArgs struct {
	// Query 指定 PromQL 查询表达式（必填）。
	Query string `json:"query" jsonschema:"PromQL query expression, e.g. 'up{namespace=\"production\"}'"`
	// Time 指定查询时间戳，支持 RFC3339 格式或相对时长（例如 "5m"），为空表示当前时间。
	Time string `json:"time,omitempty" jsonschema:"query timestamp, RFC3339 or duration ago (e.g. '5m')"`
	// PrometheusURL 指定 Prometheus 服务地址，未设置 K8S_OPS_PROMETHEUS_URL 环境变量时必填。
	PrometheusURL string `json:"prometheusURL,omitempty" jsonschema:"Prometheus server URL, e.g. 'http://prometheus:9090'"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// QueryPrometheusOutput 定义 query_prometheus 工具的结构化输出。
type QueryPrometheusOutput struct {
	Cluster string       `json:"cluster"`
	Query   string       `json:"query"`
	Type    string       `json:"resultType"`
	Results []MetricItem `json:"results"`
}

// MetricItem 表示 Prometheus 查询结果中的单个指标项。
type MetricItem struct {
	Labels map[string]string `json:"labels"`
	Value  string            `json:"value"`
}

// QueryPrometheus 对 Prometheus 服务器执行 PromQL 查询。
//
// 使用此工具获取 K8s 排错所需的指标数据：
//   - Pod CPU/内存: container_cpu_usage_seconds_total, container_memory_working_set_bytes
//   - 节点资源: node_memory_MemAvailable_bytes, node_filesystem_avail_bytes
//   - OOM 事件: kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}
//
// 示例: query_prometheus(query="sum(rate(container_cpu_usage_seconds_total{namespace='production'}[5m])) by (pod)")
func QueryPrometheus(ctx context.Context, req *mcp.CallToolRequest, args QueryPrometheusArgs) (*mcp.CallToolResult, QueryPrometheusOutput, error) {
	promURL := args.PrometheusURL
	if promURL == "" {
		promURL = prometheusURLFromEnv()
	}
	if promURL == "" {
		return errorResult("prometheusURL 为必填项（或设置 K8S_OPS_PROMETHEUS_URL 环境变量）"), QueryPrometheusOutput{}, nil
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	// 执行 Prometheus 即时查询
	result, err := executePromQuery(ctx, promURL, args.Query, args.Time)
	if err != nil {
		return errorResult(fmt.Sprintf("Prometheus 查询失败: %v", err)), QueryPrometheusOutput{}, nil
	}

	out := QueryPrometheusOutput{
		Cluster: clusterName,
		Query:   args.Query,
		Type:    result.Type,
		Results: make([]MetricItem, 0),
	}

	// 根据结果类型解析
	switch result.Type {
	case "vector":
		for _, s := range result.Vector {
			out.Results = append(out.Results, MetricItem{
				Labels: s.Metric,
				Value:  s.Value,
			})
		}
	case "matrix":
		// 矩阵结果仅显示最新的值
		for _, s := range result.Matrix {
			val := ""
			if len(s.Values) > 0 {
				val = s.Values[len(s.Values)-1].Value
			}
			out.Results = append(out.Results, MetricItem{
				Labels: s.Metric,
				Value:  val,
			})
		}
	case "scalar":
		if result.Scalar != nil {
			out.Results = append(out.Results, MetricItem{
				Labels: map[string]string{},
				Value:  result.Scalar.Value,
			})
		}
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	return textResult(string(b)), out, nil
}

// -------------------------------------------------------------------
// 7. get_alerts — 获取 Alertmanager 告警
// -------------------------------------------------------------------

// GetAlertsArgs 定义 get_alerts 工具的输入参数。
type GetAlertsArgs struct {
	// AlertmanagerURL 指定 Alertmanager 地址，未设置 K8S_OPS_ALERTMANAGER_URL 环境变量时必填。
	AlertmanagerURL string `json:"alertmanagerURL,omitempty" jsonschema:"Alertmanager URL, e.g. 'http://alertmanager:9093'"`
	// Severity 按严重级别筛选告警（例如 "critical"、"warning"）。
	Severity string `json:"severity,omitempty" jsonschema:"filter by severity label, e.g. 'critical','warning'"`
	// Filter 按告警名称或标签子串筛选。
	Filter string `json:"filter,omitempty" jsonschema:"substring filter on alert name or labels"`
	// Cluster 选择 kubeconfig context。
	Cluster string `json:"cluster,omitempty" jsonschema:"kubeconfig context name; defaults to current context"`
}

// GetAlertsOutput 定义 get_alerts 工具的结构化输出。
type GetAlertsOutput struct {
	Cluster string      `json:"cluster"`
	Count   int         `json:"count"`
	Alerts  []AlertItem `json:"alerts"`
}

// AlertItem 表示 Alertmanager 中的单条告警。
type AlertItem struct {
	Status   string            `json:"status"`
	Labels   map[string]string `json:"labels"`
	Summary  string            `json:"summary,omitempty"`
	StartsAt string            `json:"startsAt"`
	Duration string            `json:"duration"`
}

// GetAlerts 从 Alertmanager 获取正在触发的告警。
//
// 在深入排查具体问题之前，使用此工具了解当前的告警全貌。
// 默认仅返回正在触发的告警，按严重级别排序（critical 优先）。
//
// 示例: get_alerts(severity="critical")
func GetAlerts(ctx context.Context, req *mcp.CallToolRequest, args GetAlertsArgs) (*mcp.CallToolResult, GetAlertsOutput, error) {
	amURL := args.AlertmanagerURL
	if amURL == "" {
		amURL = alertmanagerURLFromEnv()
	}
	if amURL == "" {
		return errorResult("alertmanagerURL 为必填项（或设置 K8S_OPS_ALERTMANAGER_URL 环境变量）"), GetAlertsOutput{}, nil
	}

	clusterName := args.Cluster
	if clusterName == "" {
		clusterName = mgr.CurrentContext()
	}

	// 从 Alertmanager API 获取告警
	alerts, err := fetchAlertmanagerAlerts(ctx, amURL, args.Severity, args.Filter)
	if err != nil {
		return errorResult(fmt.Sprintf("获取告警失败: %v", err)), GetAlertsOutput{}, nil
	}

	out := GetAlertsOutput{
		Cluster: clusterName,
		Count:   len(alerts),
		Alerts:  alerts,
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	return textResult(string(b)), out, nil
}

// -------------------------------------------------------------------
// 工具函数
// -------------------------------------------------------------------

// formatAge 将 time.Time 转换为人类可读的时长字符串（例如 "5d"、"3h"、"30m"）。
func formatAge(t time.Time) string {
	if t.IsZero() {
		return "未知"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dy", int(d.Hours()/24/365))
	}
}
