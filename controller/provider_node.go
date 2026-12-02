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
	Enabled       bool                   `json:"enabled"`
	Models        []providerCatalogModel `json:"models"`
	EnginePortMin int                    `json:"engine_port_min"`
	EnginePortMax int                    `json:"engine_port_max"`
	RevenueShare  float64                `json:"revenue_share"`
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
	setting := operation_setting.GetProviderSetting()
	common.ApiSuccess(c, providerOverview{
		Enabled:       operation_setting.ProviderNetworkReady(),
		Models:        providerCatalogModels(),
		EnginePortMin: setting.EnginePortMin,
		EnginePortMax: setting.EnginePortMax,
		RevenueShare:  operation_setting.ProviderRevenueShare(),
		PageInfo:      pageInfo,
	})
}

type createProviderNodeRequest struct {
	Name string `json:"name"`
}

// CreateOwnProviderNode creates a pending node and returns its enrollment
// token. Only the token's hash is stored; it is shown once.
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
	if err := model.ApproveProviderNode(id); err != nil {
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

// ---- deployer API ----
//
// Not a web console API: it answers machines with HTTP status codes and
// {"success": false, "error": {"code", "message"}}; see
// docs/provider-deployer-api.md in DibuTokens.

func providerAgentError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"success": false, "error": gin.H{"code": code, "message": message}})
}

// providerBearer returns the bearer credential of the request, if any.
func providerBearer(c *gin.Context) string {
	credential, _ := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	return strings.TrimSpace(credential)
}

type providerCatalogModel struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// providerCatalogModels is the public part of the model catalog.
func providerCatalogModels() []providerCatalogModel {
	setting := operation_setting.GetProviderSetting()
	models := make([]providerCatalogModel, 0, len(setting.Models))
	for _, m := range setting.Models {
		models = append(models, providerCatalogModel{Name: m.Name, Source: m.Source})
	}
	return models
}

// GetProviderCatalog tells a deployer which models the platform accepts and
// which engine ports a node may use. It is public and holds no secrets.
func GetProviderCatalog(c *gin.Context) {
	setting := operation_setting.GetProviderSetting()
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
		"enabled":         operation_setting.ProviderNetworkReady(),
		"models":          providerCatalogModels(),
		"engine_port_min": setting.EnginePortMin,
		"engine_port_max": setting.EnginePortMax,
	}})
}

// EnrollProviderNode trades the enrollment token (Authorization: Bearer) and
// the declared endpoint for the node_key and the tailnet bootstrap. Checks
// run from cheapest to the one that touches the token, so request mistakes
// never use it up.
func EnrollProviderNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !operation_setting.ProviderNetworkReady() {
		providerAgentError(c, http.StatusServiceUnavailable, "service_unavailable", "provider network is not enabled")
		return
	}
	token := providerBearer(c)
	if !strings.HasPrefix(token, providerEnrollTokenPrefix) {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", service.ErrProviderEnrollInvalid.Error())
		return
	}
	var req service.ProviderEnrollRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.Endpoint == nil {
		providerAgentError(c, http.StatusBadRequest, "invalid_request", "a JSON body with an endpoint object is required")
		return
	}
	if err := service.ValidateProviderEndpoint(req.Endpoint); err != nil {
		providerAgentError(c, http.StatusUnprocessableEntity, "invalid_endpoint", err.Error())
		return
	}
	enrollment, err := service.EnrollProviderNode(c.Request.Context(), token, req)
	switch {
	case errors.Is(err, service.ErrProviderEnrollInvalid):
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", err.Error())
		return
	case errors.Is(err, service.ErrProviderEnrollUsed):
		providerAgentError(c, http.StatusUnauthorized, "token_used", err.Error())
		return
	case err != nil:
		common.SysError(common.LogText("provider enrollment failed: %v", err))
		providerAgentError(c, http.StatusBadGateway, "bootstrap_unavailable", "enrollment failed, retry later with the same token")
		return
	}
	common.SysLog(common.LogText("provider node %d enrolled", enrollment.NodeId))
	c.JSON(http.StatusOK, gin.H{"success": true, "data": enrollment})
}

// GetProviderAgentMe lets a deployer read its node's state with its node_key.
// It is read-only: the gateway decides the state from its own probes, never
// from what a deployer reports. A removed node keeps answering "removed".
func GetProviderAgentMe(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	key := providerBearer(c)
	if key == "" {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", "node_key required")
		return
	}
	node, err := model.GetProviderNodeByKeyHash(service.HashProviderToken(key))
	if err != nil {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", "unknown node_key")
		return
	}
	models := []string{}
	if node.Models != "" {
		models = strings.Split(node.Models, ",")
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
		"node_id":    node.Id,
		"state":      service.ProviderAgentState(node),
		"endpoint":   service.ProviderEndpoint{Type: service.ProviderEndpointTailscale, Port: node.EnginePort},
		"models":     models,
		"tailnet_ip": node.TailnetIp,
		"last_ok_at": node.LastOkAt,
		"last_error": node.LastError,
	}})
}
