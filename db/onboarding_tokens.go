package db

import (
	"sort"
	"time"

	"phaethon/config"
)

// 入网 token：与发布 token 一样只保存 secret 的 SHA-256，
// 明文仅在创建/轮换时返回一次。bucket key = SHA-256(secret)。

// ListOnboardingTokens 列出全部入网 token，按创建时间升序。
func ListOnboardingTokens() ([]*config.OnboardingToken, error) {
	tokens, err := listView[config.OnboardingToken](BucketOnboardingTokens)
	if err != nil {
		return nil, err
	}
	sort.Slice(tokens, func(i, j int) bool {
		return tokens[i].CreatedAt.Before(tokens[j].CreatedAt)
	})
	return tokens, nil
}

// GetOnboardingToken 按 ID（secret 哈希）取单条记录。
func GetOnboardingToken(id string) (*config.OnboardingToken, error) {
	return getView[config.OnboardingToken](BucketOnboardingTokens, []byte(id))
}

// FindOnboardingTokenBySecret 按明文 secret 反查记录。
func FindOnboardingTokenBySecret(secret string) (*config.OnboardingToken, error) {
	if secret == "" {
		return nil, ErrNotFound
	}
	return GetOnboardingToken(HashAPIKey(secret))
}

// PutOnboardingToken 写入记录（同 ID 覆盖）。
func PutOnboardingToken(t *config.OnboardingToken) error {
	if t == nil || t.ID == "" {
		return ErrNotFound
	}
	return Put(BucketOnboardingTokens, []byte(t.ID), t)
}

// DeleteOnboardingToken 删除记录。
func DeleteOnboardingToken(id string) error {
	return Delete(BucketOnboardingTokens, []byte(id))
}

// TouchOnboardingToken 更新最近访问时间。调用方负责限频。
func TouchOnboardingToken(id string, now time.Time) error {
	t, err := GetOnboardingToken(id)
	if err != nil {
		return err
	}
	t.LastUsedAt = &now
	return PutOnboardingToken(t)
}
