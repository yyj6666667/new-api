package controller

import (
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

// Provider earnings are a ledger only: entries are written at settlement and
// shown here; paying providers out is handled outside the gateway.

type providerEarningSummary struct {
	RevenueShare float64                      `json:"revenue_share"`
	Total        model.ProviderEarningTotals  `json:"total"`
	Since        model.ProviderEarningTotals  `json:"since"` // entries at or after the `since` query time
	Nodes        []model.ProviderEarningGroup `json:"nodes"`
}

// GetOwnProviderEarningSummary returns the signed-in provider's totals: all
// time, since a time the client picks (such as local midnight), and per node.
func GetOwnProviderEarningSummary(c *gin.Context) {
	userId := c.GetInt("id")
	since, _ := strconv.ParseInt(c.Query("since"), 10, 64)
	total, err := model.SumProviderEarnings(userId, 0)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	recent, err := model.SumProviderEarnings(userId, max(since, 0))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	nodes, err := model.SumProviderEarningsByNode(userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, providerEarningSummary{
		RevenueShare: operation_setting.ProviderRevenueShare(),
		Total:        total,
		Since:        recent,
		Nodes:        nodes,
	})
}

// GetOwnProviderEarnings pages the signed-in provider's ledger entries.
func GetOwnProviderEarnings(c *gin.Context) {
	listProviderEarnings(c, c.GetInt("id"))
}

// GetAllProviderEarnings pages every ledger entry, or one provider's with
// ?user_id=, for administrators.
func GetAllProviderEarnings(c *gin.Context) {
	userId, _ := strconv.Atoi(c.Query("user_id"))
	listProviderEarnings(c, max(userId, 0))
}

func listProviderEarnings(c *gin.Context, userId int) {
	pageInfo := common.GetPageQuery(c)
	entries, total, err := model.ListProviderEarnings(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(entries)
	common.ApiSuccess(c, pageInfo)
}

type providerEarner struct {
	model.ProviderEarningGroup
	Username string `json:"username"`
}

// GetProviderEarners lists every provider's totals since a time, largest
// first, with the platform-wide total, for administrators.
func GetProviderEarners(c *gin.Context) {
	since, _ := strconv.ParseInt(c.Query("since"), 10, 64)
	since = max(since, 0)
	pageInfo := common.GetPageQuery(c)
	groups, count, err := model.SumProviderEarningsByUser(since, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	total, err := model.SumProviderEarnings(0, since)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	ids := make([]int, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, g.Id)
	}
	names, err := model.GetProviderEarnerNames(ids)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	earners := make([]providerEarner, 0, len(groups))
	for _, g := range groups {
		earners = append(earners, providerEarner{ProviderEarningGroup: g, Username: names[g.Id]})
	}
	pageInfo.SetTotal(int(count))
	pageInfo.SetItems(earners)
	common.ApiSuccess(c, gin.H{
		"revenue_share": operation_setting.ProviderRevenueShare(),
		"total":         total,
		"page":          pageInfo,
	})
}
