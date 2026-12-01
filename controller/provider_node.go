package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

const providerEnrollTokenPrefix = "dpe_"

type providerOverview struct {
	Enabled bool   `json:"enabled"`
	Model   string `json:"model"`
	*common.PageInfo
}

// GetOwnProviderNodes lists the signed-in user's provider nodes.
func GetOwnProviderNodes(c *gin.Context) {
	listProviderNodes(c, c.GetInt("id"))
}

// GetAllProviderNodes lists every provider node for administrators.
func GetAllProviderNodes(c *gin.Context) {
	listProviderNodes(c, 0)
}

func listProviderNodes(c *gin.Context, userId int) {
	pageInfo := common.GetPageQuery(c)
	nodes, total, err := model.ListProviderNodes(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(nodes)
	common.ApiSuccess(c, providerOverview{
		Enabled:  operation_setting.ProviderNetworkReady(),
		Model:    operation_setting.GetProviderSetting().Model,
		PageInfo: pageInfo,
	})
}

type createProviderNodeRequest struct {
	Name string `json:"name"`
}

// CreateOwnProviderNode creates a pending node and returns its one-time
// enrollment token. Only the token's hash is stored; it is shown once.
func CreateOwnProviderNode(c *gin.Context) {
	if !operation_setting.ProviderNetworkReady() {
		common.ApiErrorT(c, "Provider network is not enabled")
		return
	}
	var req createProviderNodeRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorT(c, "Invalid request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 32 {
		common.ApiErrorT(c, "Node name must be 1-32 characters")
		return
	}
	userId := c.GetInt("id")
	setting := operation_setting.GetProviderSetting()
	now := common.GetTimestamp()
	count, err := model.CountLiveProviderNodes(userId, now)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if count >= int64(setting.MaxNodesPerUser) {
		common.ApiErrorT(c, "Provider node limit reached")
		return
	}
	token, err := service.NewProviderSecret(providerEnrollTokenPrefix)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	node := &model.ProviderNode{
		UserId:          userId,
		Name:            name,
		EnrollTokenHash: service.HashProviderToken(token),
		EnrollExpiresAt: now + int64(max(setting.EnrollTTLMinute, 1))*60,
	}
	if err := model.CreateProviderNode(node); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"node": node, "enroll_token": token})
}

// RevokeOwnProviderNode lets the owner remove a node at any stage.
func RevokeOwnProviderNode(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	node, err := model.GetUserProviderNode(id, c.GetInt("id"))
	if err != nil {
		common.ApiErrorT(c, "Provider node not found")
		return
	}
	revokeProviderNode(c, node)
}

// RevokeAnyProviderNode lets an administrator remove any node.
func RevokeAnyProviderNode(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	node, err := model.GetProviderNode(id)
	if err != nil {
		common.ApiErrorT(c, "Provider node not found")
		return
	}
	revokeProviderNode(c, node)
}

func revokeProviderNode(c *gin.Context, node *model.ProviderNode) {
	if err := service.RevokeProviderNode(c.Request.Context(), node); err != nil {
		providerStateError(c, err)
		return
	}
	common.SysLog(common.LogText("provider node %d revoked by user %d", node.Id, c.GetInt("id")))
	common.ApiSuccess(c, nil)
}

// ApproveProviderNode lets an administrator put a reviewed node into service.
func ApproveProviderNode(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	if err := service.ApproveProviderNode(id); err != nil {
		providerStateError(c, err)
		return
	}
	common.SysLog(common.LogText("provider node %d approved by user %d", id, c.GetInt("id")))
	common.ApiSuccess(c, nil)
}

func providerStateError(c *gin.Context, err error) {
	if errors.Is(err, model.ErrProviderNodeStateChanged) {
		common.ApiErrorT(c, "Provider node state changed, refresh and retry")
		return
	}
	common.ApiError(c, err)
}

type enrollProviderNodeRequest struct {
	Token        string `json:"token"`
	Gpu          string `json:"gpu"`
	AgentVersion string `json:"agent_version"`
}

// EnrollProviderNode is the only call a provider agent makes: it trades a
// one-time enrollment token for tailnet credentials and the engine profile.
// It is not a web console API, so it answers with plain HTTP status codes.
func EnrollProviderNode(c *gin.Context) {
	if !operation_setting.ProviderNetworkReady() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "provider network is not enabled"})
		return
	}
	var req enrollProviderNodeRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || !strings.HasPrefix(req.Token, providerEnrollTokenPrefix) {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": service.ErrProviderEnrollInvalid.Error()})
		return
	}
	enrollment, err := service.EnrollProviderNode(c.Request.Context(), req.Token, req.Gpu, req.AgentVersion)
	if errors.Is(err, service.ErrProviderEnrollInvalid) {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": err.Error()})
		return
	}
	if err != nil {
		common.SysError(common.LogText("provider enrollment failed: %v", err))
		c.JSON(http.StatusBadGateway, gin.H{"success": false, "message": "enrollment failed, retry later"})
		return
	}
	common.SysLog(common.LogText("provider node %d enrolled", enrollment.NodeId))
	c.JSON(http.StatusOK, gin.H{"success": true, "data": enrollment})
}
