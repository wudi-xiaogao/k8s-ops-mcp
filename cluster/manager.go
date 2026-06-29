// Package cluster 提供多集群 Kubernetes 客户端管理能力。
//
// 从默认路径（或 KUBECONFIG 环境变量）加载 kubeconfig，
// 维护一个以 context 名称为键的 kubernetes.Interface 映射。
// 各工具通过可选的 "cluster" 参数选择目标 context，
// 未指定时使用当前 context。
package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

// Manager 管理多集群的 Kubernetes 客户端，以 context 名称为键。
type Manager struct {
	mu       sync.RWMutex
	clients  map[string]kubernetes.Interface // context 名称 -> 客户端
	current  string                          // 当前 context 名称
	contexts []string                        // 所有可用的 context 名称
}

// NewManager 从 kubeconfig 文件创建集群管理器。
//
// 读取 KUBECONFIG 环境变量；若为空则回退到 $HOME/.kube/config。
// kubeconfig 中发现的所有 context 会被立即初始化，
// 以确保工具处理器在调用时不会因客户端创建而阻塞。
func NewManager() (*Manager, error) {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		if home := homedir.HomeDir(); home != "" {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}

	config, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("加载 kubeconfig %s 失败: %w", kubeconfig, err)
	}

	m := &Manager{
		clients: make(map[string]kubernetes.Interface),
		current: config.CurrentContext,
	}

	for name := range config.Contexts {
		clientConfig := clientcmd.NewNonInteractiveClientConfig(
			*config, name,
			&clientcmd.ConfigOverrides{},
			clientcmd.NewDefaultClientConfigLoadingRules(),
		)
		restConfig, err := clientConfig.ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("为 context %q 构建 REST 配置失败: %w", name, err)
		}
		clientset, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			return nil, fmt.Errorf("为 context %q 创建客户端失败: %w", name, err)
		}
		m.clients[name] = clientset
		m.contexts = append(m.contexts, name)
	}

	return m, nil
}

// Client 返回指定集群名称的 Kubernetes 客户端。
// 若 cluster 为空，则使用当前 context。
func (m *Manager) Client(cluster string) (kubernetes.Interface, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if cluster == "" {
		cluster = m.current
	}
	client, ok := m.clients[cluster]
	if !ok {
		return nil, fmt.Errorf("集群 %q 未找到; 可用集群: %v", cluster, m.contexts)
	}
	return client, nil
}

// CurrentContext 返回当前 kubeconfig context 的名称。
func (m *Manager) CurrentContext() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.current
}

// Contexts 返回所有可用的 context 名称列表。
func (m *Manager) Contexts() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, len(m.contexts))
	copy(out, m.contexts)
	return out
}
