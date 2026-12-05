package db

import (
	"sort"
	"time"

	"phaethon/config"
)

// 订阅发布 token。与管理 token 一样只保存 SHA-256，明文仅在创建/轮换时
// 返回一次。bucket key = SHA-256(token)。

// ListPublishTokens 列出全部发布 token，按创建时间升序。
func ListPublishTokens() ([]*config.PublishToken, error) {
	tokens, err := listView[config.PublishToken](BucketPublishTokens)
	if err != nil {
		return nil, err
	}
	sort.Slice(tokens, func(i, j int) bool {
		return tokens[i].CreatedAt.Before(tokens[j].CreatedAt)
	})
	return tokens, nil
}

// GetPublishToken 按 ID（token 哈希）取单条记录。
func GetPublishToken(id string) (*config.PublishToken, error) {
	return getView[config.PublishToken](BucketPublishTokens, []byte(id))
}

// FindPublishTokenBySecret 按明文 token 反查记录。
func FindPublishTokenBySecret(secret string) (*config.PublishToken, error) {
	if secret == "" {
		return nil, ErrNotFound
	}
	return GetPublishToken(HashAPIKey(secret))
}

// PutPublishToken 写入记录（同 ID 覆盖）。
func PutPublishToken(t *config.PublishToken) error {
	if t == nil || t.ID == "" {
		return ErrNotFound
	}
	return Put(BucketPublishTokens, []byte(t.ID), t)
}

// DeletePublishToken 删除记录。
func DeletePublishToken(id string) error {
	return Delete(BucketPublishTokens, []byte(id))
}

// TouchPublishToken 更新最近访问时间。调用方负责限频。
func TouchPublishToken(id string, now time.Time) error {
	t, err := GetPublishToken(id)
	if err != nil {
		return err
	}
	t.LastUsedAt = &now
	return PutPublishToken(t)
}
