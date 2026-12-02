package model

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	providerReserved = "reserved"
	providerSettled  = "settled"
	providerRefunded = "refunded"
)

// ProviderRelayReceipt records the account and provider selected before any
// inference bytes leave the gateway. It intentionally has no cascading foreign
// keys so revocation cannot change ownership of a completed request.
type ProviderRelayReceipt struct {
	RequestID             string `gorm:"primaryKey;type:varchar(64)"`
	State                 string `gorm:"type:varchar(16);index"`
	UserID                int
	TokenID               int
	OwnerID               int
	NodeID                int
	ChannelID             int
	Share                 float64
	ModelName             string `gorm:"type:varchar(255)"` // catalog model actually sent to the provider
	BillingModelName      string `gorm:"type:varchar(255)"` // customer pricing identity, including virtual aliases
	SubscriptionID        int
	Reserved              int
	WalletQuotaBefore     int  `gorm:"-"`
	RequirePositiveWallet bool `gorm:"-"`
	CalculatedQuota       int
	Actual                int
	Estimated             bool
	CreatedAt             int64
	UpdatedAt             int64
}

var providerRecovered atomic.Bool

// A single coordinator owns all live provider requests. It reconciles abandoned
// reservations before accepting any new ones; split log stores cannot commit atomically.
func ProviderBillingReady() bool {
	return DB != nil && DB == LOG_DB && !common.BatchUpdateEnabled && providerRecovered.Load()
}

var ErrProviderQuota = errors.New("insufficient provider request quota")
var ErrProviderTokenQuota = errors.New("insufficient token quota")

func requireProviderRow(result *gorm.DB, missing error) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return missing
	}
	return nil
}

func adjustProviderToken(tx *gorm.DB, r *ProviderRelayReceipt, delta int, checkBalance bool) error {
	if delta == 0 || r.TokenID == 0 {
		return nil
	}
	q := tx.Unscoped().Model(&Token{}).Where("id = ? AND user_id = ?", r.TokenID, r.UserID)
	if checkBalance && delta > 0 {
		q = q.Where("deleted_at IS NULL AND (unlimited_quota = ? OR remain_quota >= ?)", true, delta)
	}
	return requireProviderRow(q.Updates(map[string]any{
		"remain_quota": gorm.Expr("remain_quota - ?", delta), "used_quota": gorm.Expr("used_quota + ?", delta), "accessed_time": common.GetTimestamp(),
	}), ErrProviderTokenQuota)
}

func adjustProviderWallet(tx *gorm.DB, userID, delta int, checkBalance bool) error {
	if delta == 0 {
		return nil
	}
	q := tx.Unscoped().Model(&User{}).Where("id = ?", userID)
	if delta < 0 {
		q = q.Where("quota <= ?", common.MaxWalletQuota+int64(delta))
	}
	if delta > 0 && checkBalance {
		q = q.Where("deleted_at IS NULL AND quota >= ?", delta)
	}
	return requireProviderRow(q.Update("quota", gorm.Expr("quota - ?", delta)), ErrProviderQuota)
}

func adjustProviderReservation(tx *gorm.DB, r *ProviderRelayReceipt, delta int, checkBalance bool) error {
	if delta == 0 {
		return nil
	}
	if err := adjustProviderToken(tx, r, delta, checkBalance); err != nil {
		return err
	}
	if r.SubscriptionID != 0 {
		return postConsumeSubscriptionDeltaTx(tx, r.SubscriptionID, int64(delta))
	}
	return adjustProviderWallet(tx, r.UserID, delta, checkBalance)
}

func invalidateProviderQuota(r *ProviderRelayReceipt) {
	if !common.RedisEnabled {
		return
	}
	if err := invalidateUserCache(r.UserID); err != nil {
		common.SysError(common.LogText("provider user quota cache invalidation failed: %s", err.Error()))
	}
	if r.TokenID == 0 {
		return
	}
	var token Token
	if err := DB.Unscoped().Select("id", "key").First(&token, r.TokenID).Error; err != nil {
		common.SysError(common.LogText("provider token cache lookup failed: %s", err.Error()))
		return
	}
	if err := invalidateTokenCacheForMutation(token.Key); err != nil {
		common.SysError(common.LogText("provider token quota cache invalidation failed: %s", err.Error()))
	}
}

// ReserveProviderRelay inserts the request id and reserves its chosen funding
// source and token in one transaction. A duplicate id must never start work again.
func ReserveProviderRelay(r *ProviderRelayReceipt, subscription bool) (*SubscriptionPreConsumeResult, error) {
	if !ProviderBillingReady() {
		return nil, errors.New("provider billing is unavailable")
	}
	if r.RequestID == "" || len(r.RequestID) > 64 || r.ModelName == "" || r.BillingModelName == "" || r.UserID <= 0 || r.OwnerID <= 0 || r.NodeID <= 0 || r.ChannelID <= 0 ||
		r.Reserved < 0 || r.Reserved > common.MaxQuota || r.Share < 0 || r.Share > 1 || math.IsNaN(r.Share) {
		return nil, errors.New("invalid provider reservation")
	}
	r.State = providerReserved
	now := common.GetTimestamp()
	s := &SubscriptionPreConsumeResult{}
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(r).Error; err != nil {
			return err
		}
		if subscription {
			if err := preConsumeSubscriptionTx(tx, r.RequestID, r.UserID, int64(r.Reserved), now, s); err != nil {
				if errors.Is(err, errNoProviderSubscription) || errors.Is(err, errSubscriptionQuotaInsufficient) {
					return fmt.Errorf("%w: %w", ErrProviderQuota, err)
				}
				return err
			}
			r.SubscriptionID = s.UserSubscriptionId
			if err := tx.Model(r).Update("subscription_id", r.SubscriptionID).Error; err != nil {
				return err
			}
		} else {
			if err := adjustProviderWallet(tx, r.UserID, r.Reserved, true); err != nil {
				return err
			}
			var account User
			if err := tx.Select("quota").First(&account, r.UserID).Error; err != nil {
				return err
			}
			r.WalletQuotaBefore = account.Quota + r.Reserved
			if r.RequirePositiveWallet && r.WalletQuotaBefore <= 0 {
				return ErrProviderQuota
			}
		}
		return adjustProviderToken(tx, r, r.Reserved, true)
	})
	if err == nil {
		invalidateProviderQuota(r)
	}
	return s, err
}

func IncreaseProviderReservation(id string, target int) error {
	var r ProviderRelayReceipt
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).First(&r, "request_id = ?", id).Error; err != nil {
			return err
		}
		if r.State != providerReserved {
			return errors.New("provider reservation is closed")
		}
		if target <= r.Reserved {
			return nil
		}
		delta := target - r.Reserved
		if err := requireProviderRow(tx.Model(&r).Where("state = ? AND reserved = ?", providerReserved, r.Reserved).Update("reserved", target), errors.New("provider reservation changed")); err != nil {
			return err
		}
		return adjustProviderReservation(tx, &r, delta, true)
	})
	if err == nil {
		invalidateProviderQuota(&r)
	}
	return err
}

func RefundProviderRelay(id string) error {
	var r ProviderRelayReceipt
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ProviderRelayReceipt{}).Where("request_id = ? AND state = ?", id, providerReserved).Update("state", providerRefunded)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if err := tx.First(&r, "request_id = ?", id).Error; err != nil {
			return err
		}
		if err := adjustProviderReservation(tx, &r, -r.Reserved, false); err != nil {
			return err
		}
		if r.SubscriptionID != 0 {
			return tx.Model(&SubscriptionPreConsumeRecord{}).Where("request_id = ?", id).Update("status", "refunded").Error
		}
		return nil
	})
	if err == nil && r.UserID != 0 {
		invalidateProviderQuota(&r)
	}
	return err
}

func RecoverProviderRelayReservations() error {
	providerRecovered.Store(false)
	if DB == nil || DB != LOG_DB || common.BatchUpdateEnabled {
		return nil
	}
	for {
		var ids []string
		if err := DB.Model(&ProviderRelayReceipt{}).Where("state = ?", providerReserved).Order("request_id").Limit(100).Pluck("request_id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			if err := RefundProviderRelay(id); err != nil {
				return err
			}
		}
	}
	providerRecovered.Store(true)
	return nil
}

// SettleProviderRelay commits the charge, usage counters, consume log, and
// provider earning together. Only the transaction that claims the reservation
// commits a result, including when the first successful commit lost its reply.
func SettleProviderRelay(id string, priced *Log, other *LogOther, estimated, hasUsage bool) (int, error) {
	if priced == nil {
		return 0, errors.New("missing provider usage log")
	}
	logCopy := *priced
	log := &logCopy
	actual := priced.Quota
	if !ProviderBillingReady() || log == nil || log.Quota < 0 || log.Quota > common.MaxQuota || log.PromptTokens < 0 || log.CompletionTokens < 0 {
		return 0, errors.New("invalid provider settlement")
	}
	var r ProviderRelayReceipt
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ProviderRelayReceipt{}).Where("request_id = ? AND state = ?", id, providerReserved).Updates(map[string]any{"state": providerSettled, "calculated_quota": priced.Quota, "actual": priced.Quota, "estimated": estimated})
		if result.Error != nil {
			return result.Error
		}
		if err := tx.First(&r, "request_id = ?", id).Error; err != nil {
			return err
		}
		if r.ChannelID != log.ChannelId || r.UserID != log.UserId || r.TokenID != log.TokenId || log.RequestId != id || r.BillingModelName != log.ModelName {
			return errors.New("provider settlement identity changed")
		}
		if result.RowsAffected == 0 {
			if r.State == providerSettled && r.CalculatedQuota == priced.Quota && r.Estimated == estimated {
				actual = r.Actual
				return nil
			}
			return errors.New("provider reservation was already finalized")
		}
		// Other in-flight requests may have reserved the remainder of a
		// capped subscription. Charge the reserved amount plus only the
		// extra quota still available under the same subscription row lock.
		if r.SubscriptionID != 0 && actual > r.Reserved {
			var sub UserSubscription
			if err := lockForUpdate(tx).First(&sub, r.SubscriptionID).Error; err != nil {
				return err
			}
			remaining := max(int64(0), sub.AmountTotal-sub.AmountUsed)
			if sub.AmountTotal > 0 && int64(actual-r.Reserved) > remaining {
				actual = r.Reserved + int(remaining) // remaining < actual - reserved <= MaxQuota
				log.Quota = actual
				if err := tx.Model(&r).Update("actual", actual).Error; err != nil {
					return err
				}
				if other == nil {
					other = NewLogOther()
				}
				other.SetPublic("calculated_quota", priced.Quota)
				other.SetPublic("actual_quota", actual)
				other.SetPublic("quota_shortfall_reason", "subscription_limit")
				other.SetPublic("subscription_post_delta", actual-r.Reserved)
				other.SetPublic("subscription_consumed", actual)
				other.SetPublic("subscription_used", sub.AmountUsed+int64(actual-r.Reserved))
				other.SetPublic("subscription_remain", 0)
				log.Other = other.JSONString()
			}
		}
		if err := adjustProviderReservation(tx, &r, log.Quota-r.Reserved, false); err != nil {
			return err
		}
		if hasUsage {
			if err := requireProviderRow(tx.Unscoped().Model(&User{}).Where("id = ?", r.UserID).Updates(map[string]any{"used_quota": gorm.Expr("used_quota + ?", log.Quota), "request_count": gorm.Expr("request_count + 1")}), gorm.ErrRecordNotFound); err != nil {
				return err
			}
			if log.Quota > 0 {
				// Channel deletion after dispatch is permitted. The durable receipt
				// and ledger retain the original channel, node and owner.
				if err := tx.Model(&Channel{}).Where("id = ?", r.ChannelID).Update("used_quota", gorm.Expr("used_quota + ?", log.Quota)).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Create(log).Error; err != nil {
			return err
		}
		if log.Quota == 0 {
			return nil
		}
		earned, clamp := common.QuotaFromFloatChecked(float64(log.Quota) * r.Share)
		if clamp != nil {
			return clamp
		}
		return tx.Create(&ProviderEarning{
			RequestId: id, UserId: r.OwnerID, NodeId: r.NodeID, ChannelId: r.ChannelID,
			ModelName: r.ModelName, PromptTokens: log.PromptTokens, CompletionTokens: log.CompletionTokens,
			CustomerQuota: log.Quota, Quota: earned, Estimated: estimated, CreatedAt: log.CreatedAt,
		}).Error
	})
	if err == nil {
		invalidateProviderQuota(&r)
	}
	return actual, err
}
