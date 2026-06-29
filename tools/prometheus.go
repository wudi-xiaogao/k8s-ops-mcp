// Package tools 实现 Prometheus 和 Alertmanager 的 HTTP 客户端辅助功能。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// -------------------------------------------------------------------
// Prometheus HTTP 客户端
// -------------------------------------------------------------------

// prometheusURLFromEnv 从环境变量读取 Prometheus URL。
func prometheusURLFromEnv() string {
	return os.Getenv("K8S_OPS_PROMETHEUS_URL")
}

// promQueryResponse 模型化 Prometheus API 的响应结构。
type promQueryResponse struct {
	Status string        `json:"status"`
	Data   promQueryData `json:"data"`
	Error  string        `json:"error,omitempty"`
}

// promQueryData 表示 Prometheus 查询响应中的 data 字段。
type promQueryData struct {
	Type   string          `json:"resultType"`
	Result json.RawMessage `json:"result"`
}

// promSample 表示 Prometheus 即时向量中的单个样本。
type promSample struct {
	Metric map[string]string `json:"metric"`
	Value  [2]interface{}    `json:"value"` // [时间戳, 值]
}

// promMatrixSample 表示 Prometheus 范围向量中的单个样本序列。
type promMatrixSample struct {
	Metric map[string]string  `json:"metric"`
	Values []promMatrixValue  `json:"values"`
}

// promMatrixValue 表示范围向量中的单个时间-值对。
type promMatrixValue [2]interface{}

// promScalar 表示 Prometheus 标量结果。
type promScalar [2]interface{}

// promResult 是经过处理的查询结果，供工具处理器使用。
type promResult struct {
	Type   string
	Vector []struct {
		Metric map[string]string
		Value  string
	}
	Matrix []struct {
		Metric map[string]string
		Values []struct {
			Timestamp float64
			Value     string
		}
	}
	Scalar *struct {
		Value string
	}
}

// executePromQuery 执行 PromQL 即时查询。
//
// 向指定 Prometheus 服务器发送 HTTP GET 请求，
// 解析响应并返回结构化的查询结果。
func executePromQuery(ctx context.Context, promURL, query, timeStr string) (*promResult, error) {
	u, err := url.Parse(promURL)
	if err != nil {
		return nil, fmt.Errorf("解析 Prometheus URL 失败: %w", err)
	}
	u.Path = "/api/v1/query"
	q := u.Query()
	q.Set("query", query)
	if timeStr != "" {
		t, err := parseTimeStr(timeStr)
		if err != nil {
			return nil, fmt.Errorf("解析时间 %q 失败: %w", timeStr, err)
		}
		q.Set("time", fmt.Sprintf("%d", t.Unix()))
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Prometheus 失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Prometheus 返回 HTTP %d", resp.StatusCode)
	}

	var promResp promQueryResponse
	if err := json.NewDecoder(resp.Body).Decode(&promResp); err != nil {
		return nil, fmt.Errorf("解码 Prometheus 响应失败: %w", err)
	}
	if promResp.Status != "success" {
		return nil, fmt.Errorf("Prometheus 错误: %s", promResp.Error)
	}

	result := &promResult{Type: promResp.Data.Type}

	// 根据结果类型分别解析
	switch promResp.Data.Type {
	case "vector":
		// 解析即时向量结果
		var samples []promSample
		if err := json.Unmarshal(promResp.Data.Result, &samples); err != nil {
			return nil, fmt.Errorf("解码即时向量结果失败: %w", err)
		}
		for _, s := range samples {
			val := ""
			if len(s.Value) >= 2 {
				val = fmt.Sprintf("%v", s.Value[1])
			}
			result.Vector = append(result.Vector, struct {
				Metric map[string]string
				Value  string
			}{Metric: s.Metric, Value: val})
		}
	case "matrix":
		// 解析范围向量结果
		var samples []promMatrixSample
		if err := json.Unmarshal(promResp.Data.Result, &samples); err != nil {
			return nil, fmt.Errorf("解码范围向量结果失败: %w", err)
		}
		for _, s := range samples {
			var vals []struct {
				Timestamp float64
				Value     string
			}
			for _, v := range s.Values {
				ts := 0.0
				val := ""
				if len(v) >= 2 {
					if f, ok := v[0].(float64); ok {
						ts = f
					}
					val = fmt.Sprintf("%v", v[1])
				}
				vals = append(vals, struct {
					Timestamp float64
					Value     string
				}{Timestamp: ts, Value: val})
			}
			result.Matrix = append(result.Matrix, struct {
				Metric map[string]string
				Values []struct {
					Timestamp float64
					Value     string
				}
			}{Metric: s.Metric, Values: vals})
		}
	case "scalar":
		// 解析标量结果
		var s promScalar
		if err := json.Unmarshal(promResp.Data.Result, &s); err != nil {
			return nil, fmt.Errorf("解码标量结果失败: %w", err)
		}
		val := ""
		if len(s) >= 2 {
			val = fmt.Sprintf("%v", s[1])
		}
		result.Scalar = &struct{ Value string }{Value: val}
	}

	return result, nil
}

// parseTimeStr 将时间字符串解析为 time.Time。
// 支持 RFC3339 格式或相对时长（例如 "5m" 表示 5 分钟前）。
func parseTimeStr(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("非 RFC3339 格式也非时长: %q", s)
	}
	return time.Now().Add(-d), nil
}

// -------------------------------------------------------------------
// Alertmanager HTTP 客户端
// -------------------------------------------------------------------

// alertmanagerURLFromEnv 从环境变量读取 Alertmanager URL。
func alertmanagerURLFromEnv() string {
	return os.Getenv("K8S_OPS_ALERTMANAGER_URL")
}

// amAlert 模型化 Alertmanager API 返回的告警结构。
type amAlert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt"`
}

// fetchAlertmanagerAlerts 从 Alertmanager API 获取告警列表。
//
// 支持按严重级别（severity）和标签子串（filter）筛选，
// 结果按严重级别排序：critical > warning > info > 其他。
func fetchAlertmanagerAlerts(ctx context.Context, amURL, severity, filter string) ([]AlertItem, error) {
	u, err := url.Parse(amURL)
	if err != nil {
		return nil, fmt.Errorf("解析 Alertmanager URL 失败: %w", err)
	}
	u.Path = "/api/v2/alerts"
	q := u.Query()
	q.Set("filter", "status=firing")
	if severity != "" {
		q.Set("filter", fmt.Sprintf("severity=%s,status=firing", severity))
	}
	q.Set("active", "true")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Alertmanager 失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Alertmanager 返回 HTTP %d", resp.StatusCode)
	}

	var amAlerts []amAlert
	if err := json.NewDecoder(resp.Body).Decode(&amAlerts); err != nil {
		return nil, fmt.Errorf("解码 Alertmanager 响应失败: %w", err)
	}

	var result []AlertItem
	for _, a := range amAlerts {
		// 应用子串过滤
		if filter != "" {
			matched := false
			for k, v := range a.Labels {
				if strings.Contains(k, filter) || strings.Contains(v, filter) {
					matched = true
					break
				}
			}
			if !matched {
				if strings.Contains(a.Annotations["summary"], filter) {
					matched = true
				}
			}
			if !matched {
				continue
			}
		}

		// 计算告警持续时长
		startTime, _ := time.Parse(time.RFC3339, a.StartsAt)
		duration := ""
		if !startTime.IsZero() {
			duration = formatAge(startTime)
		}

		result = append(result, AlertItem{
			Status:   a.Status,
			Labels:   a.Labels,
			Summary:  a.Annotations["summary"],
			StartsAt: a.StartsAt,
			Duration: duration,
		})
	}

	// 按严重级别排序：critical > warning > info > 其他
	sort.Slice(result, func(i, j int) bool {
		si := severityOrder(result[i].Labels["severity"])
		sj := severityOrder(result[j].Labels["severity"])
		return si < sj
	})

	return result, nil
}

// severityOrder 将严重级别标签映射为排序优先级。
// 数值越小优先级越高：critical=0, warning=1, info=2, 其他=3。
func severityOrder(s string) int {
	switch strings.ToLower(s) {
	case "critical":
		return 0
	case "warning":
		return 1
	case "info":
		return 2
	default:
		return 3
	}
}
