// 控制台中转原语（切片3/4）：本节点 admin 经 gVisor socket 控制台通道查询/操作远端节点任务。
// 中转无状态：每次请求现拨现转，权威状态永远在目标节点（设计 §0/§5）。
package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"phaethon/db"
	"phaethon/mesh"
	"phaethon/util"
)

// SetConsoleMesh 注入 mesh 管理器（控制台地址计算 + netstack 拨号）。main 接线一次。
func (s *AdminServer) SetConsoleMesh(m *mesh.MeshManager) {
	s.consoleMesh = m
}

// SetRosterAuthorizer 注入节点证书的 roster 校验（admin mTLS 的 CN=nodeID
// 分支）。"all" 运维证书不经过此校验；nil 时保持旧的链+CN 行为。
func (s *AdminServer) SetRosterAuthorizer(f func(nodeID, fingerprint string) bool) {
	s.rosterAuthorizer = f
}

// consoleClient 控制面 HTTP 客户端：TLS-only + 对端链验/CN 核对（S4 加固）。
func (s *AdminServer) consoleClient(nodeID string) (*http.Client, error) {
	if s.consoleMesh == nil {
		return nil, fmt.Errorf("console mesh 未注入")
	}
	return s.consoleMesh.ConsoleHTTPClientForNode(nodeID, 15*time.Second)
}

// consoleGet 向目标节点控制台发起带 token 的 GET，解析 JSON 应答到 out。
func (s *AdminServer) consoleGet(nodeID, path string, out interface{}) error {
	client, err := s.consoleClient(nodeID)
	if err != nil {
		return err
	}
	addr, err := s.consoleMesh.ConsoleAddrForNode(nodeID)
	if err != nil {
		return err
	}
	token, err := db.GetPeerToken(nodeID)
	if err != nil {
		return fmt.Errorf("读取 %s 的 token: %w", nodeID, err)
	}
	url := fmt.Sprintf("https://%s%s", addr, path)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("X-Admin-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("console %s: %w", addr, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("console %s%s: status %d body=%.200s", addr, path, resp.StatusCode, string(body))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("console %s%s 应答解析: %w", addr, path, err)
	}
	return nil
}

// consolePost 向目标节点控制台发起带 token 的 POST。
func (s *AdminServer) consolePost(nodeID, path string, payload interface{}, out interface{}) error {
	client, err := s.consoleClient(nodeID)
	if err != nil {
		return err
	}
	addr, err := s.consoleMesh.ConsoleAddrForNode(nodeID)
	if err != nil {
		return err
	}
	token, err := db.GetPeerToken(nodeID)
	if err != nil {
		return fmt.Errorf("读取 %s 的 token: %w", nodeID, err)
	}
	body, _ := json.Marshal(payload)
	url := fmt.Sprintf("https://%s%s", addr, path)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Admin-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("console %s: %w", addr, err)
	}
	defer resp.Body.Close()
	rbody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("console %s%s: status %d body=%.300s", addr, path, resp.StatusCode, string(rbody))
	}
	if out != nil {
		if err := json.Unmarshal(rbody, out); err != nil {
			return fmt.Errorf("console %s%s 应答解析: %w", addr, path, err)
		}
	}
	util.LogModuleDebug("admin", "console relay %s%s ok", addr, path)
	return nil
}

// consoleGetRaw GET 并返回原始应答体（1MB 兜底上限内）。
func (s *AdminServer) consoleGetRaw(nodeID, path string) ([]byte, error) {
	client, err := s.consoleClient(nodeID)
	if err != nil {
		return nil, err
	}
	addr, err := s.consoleMesh.ConsoleAddrForNode(nodeID)
	if err != nil {
		return nil, err
	}
	token, err := db.GetPeerToken(nodeID)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 的 token: %w", nodeID, err)
	}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s%s", addr, path), nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-Admin-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("console %s: %w", addr, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("console %s%s: status %d body=%.200s", addr, path, resp.StatusCode, string(body))
	}
	return body, nil
}

// QueryPeerTaskState 查询目标节点上某任务的当前状态（跨节点依赖解析用）。
// 通信失败向上返回错误——调度器把"对端不可达"当作原地等待，不级联失败。
func (s *AdminServer) QueryPeerTaskState(nodeID, taskID string) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	if err := s.consoleGet(nodeID, "/api/tasks/"+taskID, &out); err != nil {
		return "", err
	}
	return out.State, nil
}
