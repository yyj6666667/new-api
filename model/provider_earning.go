package model

import (
	"gorm.io/gorm/clause"
)

// ProviderEarning is one ledger entry: the provider's share of one settled
// customer request served by one of their nodes. It is append-only and keyed
// by the request id, so every entry matches exactly one consume log.
type ProviderEarning struct {
	Id               int    `json:"id"`
	RequestId        string `json:"request_id" gorm:"type:varchar(64);uniqueIndex"`
	UserId           int    `json:"user_id" gorm:"index:idx_provider_earning_user_time,priority:1"` // the provider
	NodeId           int    `json:"node_id" gorm:"index"`
	ChannelId        int    `json:"channel_id"`
	ModelName        string `json:"model_name" gorm:"type:varchar(128)"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	CustomerQuota    int    `json:"customer_quota"` // what the customer was charged
	Quota            int    `json:"quota"`          // what the provider earned
	Estimated        bool   `json:"estimated"`      // the node returned no usage; the charge used the gateway's estimate
	CreatedAt        int64  `json:"created_at" gorm:"index:idx_provider_earning_user_time,priority:2"`
}

// CreateProviderEarning records an entry once; a repeated request id is a
// no-op, so a retried settlement can never pay twice.
func CreateProviderEarning(entry *ProviderEarning) error {
	return DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "request_id"}}, DoNothing: true}).Create(entry).Error
}

type ProviderEarningTotals struct {
	Quota         int64 `json:"quota"`
	CustomerQuota int64 `json:"customer_quota"`
	Requests      int64 `json:"requests"`
	Tokens        int64 `json:"tokens"`
}

const providerEarningTotalsSelect = "COALESCE(SUM(quota), 0) AS quota, COALESCE(SUM(customer_quota), 0) AS customer_quota, " +
	"COUNT(*) AS requests, COALESCE(SUM(prompt_tokens + completion_tokens), 0) AS tokens"

// SumProviderEarnings totals a provider's entries created at or after since;
// userId 0 totals every provider.
func SumProviderEarnings(userId int, since int64) (ProviderEarningTotals, error) {
	var totals ProviderEarningTotals
	query := DB.Model(&ProviderEarning{}).Select(providerEarningTotalsSelect).Where("created_at >= ?", since)
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	err := query.Scan(&totals).Error
	return totals, err
}

type ProviderEarningGroup struct {
	Id int `json:"id"` // node id or user id, depending on the grouping
	ProviderEarningTotals
}

// SumProviderEarningsByNode totals a provider's entries per node.
func SumProviderEarningsByNode(userId int) ([]ProviderEarningGroup, error) {
	var groups []ProviderEarningGroup
	err := DB.Model(&ProviderEarning{}).Select("node_id AS id, "+providerEarningTotalsSelect).
		Where("user_id = ?", userId).Group("node_id").Scan(&groups).Error
	return groups, err
}

// SumProviderEarningsByUser totals every provider's entries since a time,
// largest earners first.
func SumProviderEarningsByUser(since int64, startIdx, pageSize int) ([]ProviderEarningGroup, int64, error) {
	base := DB.Model(&ProviderEarning{}).Where("created_at >= ?", since)
	var total int64
	if err := base.Distinct("user_id").Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var groups []ProviderEarningGroup
	err := DB.Model(&ProviderEarning{}).Select("user_id AS id, "+providerEarningTotalsSelect).
		Where("created_at >= ?", since).Group("user_id").
		Order("quota DESC").Order("user_id").Offset(startIdx).Limit(pageSize).Scan(&groups).Error
	return groups, total, err
}

// ListProviderEarnings pages a provider's entries, newest first; userId 0
// lists every provider.
func ListProviderEarnings(userId int, startIdx, pageSize int) ([]*ProviderEarning, int64, error) {
	query := DB.Model(&ProviderEarning{})
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var entries []*ProviderEarning
	err := query.Order("id DESC").Offset(startIdx).Limit(pageSize).Find(&entries).Error
	return entries, total, err
}

// GetProviderEarnerNames maps user ids to usernames for the earners list.
func GetProviderEarnerNames(ids []int) (map[int]string, error) {
	names := make(map[int]string, len(ids))
	if len(ids) == 0 {
		return names, nil
	}
	var users []User
	if err := DB.Select("id", "username").Where("id IN ?", ids).Find(&users).Error; err != nil {
		return nil, err
	}
	for _, u := range users {
		names[u.Id] = u.Username
	}
	return names, nil
}
