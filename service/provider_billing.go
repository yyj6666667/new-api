package service

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

func BindProviderDispatch(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if !common.GetContextKeyBool(c, constant.ContextKeyProviderChannel) {
		return nil
	}
	unavailable := func() *types.NewAPIError {
		return types.NewErrorWithStatusCode(errors.New("provider route is unavailable"), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
	}
	if info.Provider != nil {
		return nil
	}
	if c.Request.Method != http.MethodPost || (info.RelayMode != relayconstant.RelayModeChatCompletions && info.RelayMode != relayconstant.RelayModeResponses) {
		return unavailable()
	}
	if !ProviderNetworkReady() {
		return unavailable()
	}
	id := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	endpoint := common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl)
	client, err := ProviderRelayHTTPClient(id, endpoint, info.OriginModelName)
	if err != nil {
		return unavailable()
	}
	route := client.Transport.(*providerRelayTransport)
	var node model.ProviderNode
	err = model.DB.WithContext(c.Request.Context()).Select("engine_key").
		Where("id = ? AND user_id = ? AND channel_id = ?", route.nodeID, route.ownerID, id).Take(&node).Error
	if err != nil || node.EngineKey == "" {
		return unavailable()
	}
	info.Provider = &relaycommon.ProviderDispatch{ModelName: info.OriginModelName, NodeID: route.nodeID, OwnerID: route.ownerID, ChannelID: id, BaseURL: endpoint, NodeKey: node.EngineKey, Client: client}
	return nil
}

type providerBillingSession struct {
	info     *relaycommon.RelayInfo
	reserved int
	closed   bool
}

func reserveProviderBilling(c *gin.Context, info *relaycommon.RelayInfo, quota int) *types.NewAPIError {
	p := info.Provider
	if !info.IsPlayground && info.TokenId <= 0 {
		return types.NewError(errors.New("missing provider billing token"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	tokenID := info.TokenId
	if info.IsPlayground {
		tokenID = 0
	}
	pref := common.NormalizeBillingPreference(info.UserSetting.BillingPreference)
	try := func(subscription bool) error {
		amount := quota
		if subscription {
			amount = max(amount, 1)
		}
		r := model.ProviderRelayReceipt{
			RequestID: info.RequestId, UserID: info.UserId, TokenID: tokenID,
			ModelName: p.ModelName, BillingModelName: info.GetBillingModelName(),
			OwnerID: p.OwnerID, NodeID: p.NodeID, ChannelID: p.ChannelID,
			Share: operation_setting.ProviderRevenueShare(), Reserved: amount, RequirePositiveWallet: !info.PriceData.FreeModel,
		}
		sub, err := model.ReserveProviderRelay(&r, subscription)
		if err != nil {
			return err
		}
		info.Billing = &providerBillingSession{info: info, reserved: amount}
		info.UserQuota = r.WalletQuotaBefore
		info.BillingSource = BillingSourceWallet
		info.FinalPreConsumedQuota = amount
		if subscription {
			info.BillingSource = BillingSourceSubscription
			info.SubscriptionId = sub.UserSubscriptionId
			info.SubscriptionPreConsumed = sub.PreConsumed
			info.SubscriptionAmountTotal = sub.AmountTotal
			info.SubscriptionAmountUsedAfterPreConsume = sub.AmountUsedAfter
			if plan, err := model.GetSubscriptionPlanInfoByUserSubscriptionId(sub.UserSubscriptionId); err == nil && plan != nil {
				info.SubscriptionPlanId = plan.PlanId
				info.SubscriptionPlanTitle = plan.PlanTitle
			}
		}
		return nil
	}
	var err error
	if info.PriceData.FreeModel || pref == "wallet_only" {
		err = try(false)
	} else if pref == "subscription_only" {
		err = try(true)
	} else if pref == "wallet_first" {
		err = try(false)
		if errors.Is(err, model.ErrProviderQuota) {
			err = try(true)
		}
	} else {
		err = try(true)
		if errors.Is(err, model.ErrProviderQuota) {
			var allow bool
			allow, err = model.UserActiveSubscriptionsAllowWalletOverflow(info.UserId)
			if err == nil {
				if allow {
					err = try(false)
				} else {
					err = model.ErrProviderQuota
				}
			}
		}
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, model.ErrProviderQuota) || errors.Is(err, model.ErrProviderTokenQuota) {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
}

// The provider's charge must include its consume log and earning. Other
// settlement entry points cannot commit only part of that transaction.
func (s *providerBillingSession) Settle(int) error {
	return errors.New("provider settlement requires the consume log")
}
func (s *providerBillingSession) NeedsRefund() bool { return !s.closed }
func (s *providerBillingSession) Refund(c *gin.Context) {
	if s.closed {
		return
	}
	if err := model.RefundProviderRelay(s.info.RequestId); err != nil {
		logger.LogError(c, common.LogText("provider reservation refund failed: %s", err.Error()))
		return
	}
	s.closed = true
}
func (s *providerBillingSession) GetPreConsumedQuota() int { return s.reserved }
func (s *providerBillingSession) Reserve(quota int) error  { return s.ReserveBeforeSubmit(quota) }
func (s *providerBillingSession) ReserveBeforeSubmit(quota int) error {
	if quota <= s.reserved {
		return nil
	}
	if err := model.IncreaseProviderReservation(s.info.RequestId, quota); err != nil {
		return err
	}
	if s.info.SubscriptionId != 0 {
		s.info.SubscriptionPreConsumed += int64(quota - s.reserved)
		s.info.SubscriptionAmountUsedAfterPreConsume += int64(quota - s.reserved)
	}
	s.reserved = quota
	s.info.FinalPreConsumedQuota = quota
	return nil
}
