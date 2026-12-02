package service

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// RecordProviderEarning credits the provider whose node served a settled
// request with their share of what the customer was charged. It runs after
// settlement and the consume log, never changes the customer's charge, and
// only logs on failure. Requests on other channels are ignored; estimated
// marks a charge based on the gateway's own token estimate because the node
// returned no usage.
func RecordProviderEarning(c *gin.Context, channelId int, modelName string, promptTokens, completionTokens, customerQuota int, estimated bool) {
	if channelId <= 0 || customerQuota <= 0 {
		return
	}
	// Only provider channels carry this name prefix; skip the lookup for all others.
	if !strings.HasPrefix(common.GetContextKeyString(c, constant.ContextKeyChannelName), ProviderChannelNamePrefix) {
		return
	}
	node, err := model.GetProviderNodeByChannel(channelId)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return
	}
	if err != nil {
		logger.LogError(c, common.LogText("provider earning: find node of channel %d: %v", channelId, err))
		return
	}
	// The share is bounded to [0, 1], so the earning never exceeds the charge
	// and never goes negative; saturation is logged by the helper.
	earned, clamp := common.QuotaFromFloatChecked(float64(customerQuota) * operation_setting.ProviderRevenueShare())
	if clamp != nil {
		logger.LogWarn(c, common.LogText("provider earning: quota clamped for channel %d: %v", channelId, clamp))
	}
	requestId := c.GetString(common.RequestIdKey)
	if requestId == "" {
		logger.LogError(c, common.LogText("provider earning: request without id on channel %d", channelId))
		return
	}
	err = model.CreateProviderEarning(&model.ProviderEarning{
		RequestId:        requestId,
		UserId:           node.UserId,
		NodeId:           node.Id,
		ChannelId:        channelId,
		ModelName:        modelName,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CustomerQuota:    customerQuota,
		Quota:            earned,
		Estimated:        estimated,
		CreatedAt:        common.GetTimestamp(),
	})
	if err != nil {
		logger.LogError(c, common.LogText("provider earning: record request %s: %v", requestId, err))
	}
}
