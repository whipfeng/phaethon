// 节点凭据存储：协调器持有目标节点的 API token（目标管理员手动分发授权）。
// 语义：拿到某节点的 token = 该节点管理员授权协调器操作它。
// token 以明文存储于协调器库——协调器库本身含代理凭据，同一敏感级别。
package db

import (
	bolt "go.etcd.io/bbolt"
)

// BucketPeerTokens 保存 {nodeId → api token}（协调器侧）。
var BucketPeerTokens = []byte("peer-tokens")

// PutPeerToken 录入/更新目标节点的 token。
// 注意：不能走通用 Put()——它 json.Marshal(value)，[]byte 会被编码成
// base64 字符串，读回的 token 与明文不符导致认证 401（2026-11-30 实锤）。
// 这里直接用 bolt 原生写原始字节。
func PutPeerToken(node, token string) error {
	stored, err := sealRawBytes(BucketPeerTokens, []byte(node), []byte(token))
	if err != nil {
		return err
	}
	return globalDB.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(BucketPeerTokens)
		if err != nil {
			return err
		}
		return b.Put([]byte(node), stored)
	})
}

// GetPeerToken 读取目标节点的 token；未配置返回 ("", nil)。
func GetPeerToken(node string) (string, error) {
	var token string
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketPeerTokens)
		if b == nil {
			return nil
		}
		v := b.Get([]byte(node))
		if v == nil {
			return nil
		}
		plain, derr := openRawBytes(BucketPeerTokens, []byte(node), v)
		if derr != nil {
			return derr
		}
		token = string(plain)
		return nil
	})
	return token, err
}

// DeletePeerToken 移除目标节点的 token（收回授权）。
func DeletePeerToken(node string) error {
	return Delete(BucketPeerTokens, []byte(node))
}

// ListPeerTokens 返回全部 {nodeId → token}。
func ListPeerTokens() (map[string]string, error) {
	result := make(map[string]string)
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketPeerTokens)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			plain, err := openRawBytes(BucketPeerTokens, k, v)
			if err != nil {
				return err
			}
			result[string(k)] = string(plain)
			return nil
		})
	})
	return result, err
}
