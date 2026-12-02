package controller

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const providerEnrollTokenPrefix = "dpe_"

type providerOverview struct {
	Enabled      bool                   `json:"enabled"`
	Models       []providerCatalogModel `json:"models"`
	RevenueShare float64                `json:"revenue_share"`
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
	for _, node := range nodes {
		node.Endpoint = service.EffectiveProviderEndpoint(node)
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(nodes)
	common.ApiSuccess(c, providerOverview{
		Enabled:      service.ProviderNetworkReady(),
		Models:       providerCatalogModels(),
		RevenueShare: operation_setting.ProviderRevenueShare(),
		PageInfo:     pageInfo,
	})
}

type createProviderNodeRequest struct {
	Name string `json:"name"`
}

// CreateOwnProviderNode creates a pending node and returns its enrollment
// token. Only the token's hash is stored; it is shown once.
func CreateOwnProviderNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !service.ProviderNetworkReady() {
		common.ApiErrorT(c, "Provider network is not enabled")
		return
	}
	var req createProviderNodeRequest
	if err := common.DecodeJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10), &req); err != nil {
		common.ApiErrorT(c, "Invalid request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 32 {
		common.ApiErrorT(c, "Node name must be 1-32 characters")
		return
	}
	userId := c.GetInt("id")
	now := common.GetTimestamp()
	token, err := service.NewProviderSecret(providerEnrollTokenPrefix)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	node := &model.ProviderNode{
		UserId:          userId,
		Name:            name,
		EnrollTokenHash: service.HashProviderToken(token),
		EnrollExpiresAt: now + 30*60,
	}
	if err := service.CreateProviderNode(node); err != nil {
		if errors.Is(err, service.ErrProviderNodeLimit) {
			common.ApiErrorT(c, "Provider node limit reached")
			return
		}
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
	if len(c.Request.Header.Values("Authorization")) != 1 {
		return ""
	}
	scheme, credential, ok := strings.Cut(c.GetHeader("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.ContainsAny(credential, " \t\r\n") {
		return ""
	}
	return credential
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

// GetProviderRequirements publishes the supported models and network types.
func GetProviderRequirements(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
		"enabled":            service.ProviderNetworkReady(),
		"models":             providerCatalogModels(),
		"supported_networks": []string{service.ProviderEndpointTailscale},
	}})
}

// EnrollProviderNode exchanges the enrollment token for device credentials.
func EnrollProviderNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	token := providerBearer(c)
	if !strings.HasPrefix(token, providerEnrollTokenPrefix) {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", service.ErrProviderEnrollInvalid.Error())
		return
	}
	fields, ok := providerAgentFields(c, "gpu", "agent_version")
	if !ok || len(fields["gpu"]) > 255 || len(fields["agent_version"]) > 32 {
		_, err := service.CheckProviderEnrollToken(token)
		if err != nil {
			providerEnrollError(c, err)
			return
		}
		providerAgentError(c, http.StatusBadRequest, "invalid_request", "expected optional gpu and agent_version strings within their length limits")
		return
	}
	enrollment, err := service.EnrollProviderNode(c.Request.Context(), token, service.ProviderEnrollRequest{Gpu: fields["gpu"], AgentVersion: fields["agent_version"]})
	if err != nil {
		providerEnrollError(c, err)
		return
	}
	common.SysLog(common.LogText("provider node %d enrolled", enrollment.NodeId))
	c.JSON(http.StatusOK, gin.H{"success": true, "data": enrollment})
}

func providerAgentFields(c *gin.Context, allowed ...string) (map[string]string, bool) {
	var body map[string]*string
	if err := common.DecodeJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10), &body); err != nil || body == nil {
		return nil, false
	}
	fields := make(map[string]string, len(body))
	for key, val := range body {
		if !slices.Contains(allowed, key) || val == nil {
			return nil, false
		}
		fields[key] = *val
	}
	return fields, true
}

func providerEnrollError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrProviderEnrollInvalid):
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", err.Error())
		return
	case errors.Is(err, service.ErrProviderEnrollUsed):
		providerAgentError(c, http.StatusUnauthorized, "token_used", err.Error())
		return
	case errors.Is(err, service.ErrProviderUnavailable):
		providerAgentError(c, http.StatusServiceUnavailable, "service_unavailable", "provider network is unavailable")
		return
	default:
		common.SysError(common.LogText("provider enrollment failed: %v", err))
		providerAgentError(c, http.StatusBadGateway, "bootstrap_unavailable", "enrollment failed, retry later with the same token")
	}
}

// GetProviderAgentMe lets a deployer read its node's state with its node_key.
// It is read-only: the gateway decides the state from its own probes, never
// from what a deployer reports. A removed node keeps answering "removed".
func GetProviderAgentMe(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	node := providerAgentNode(c, true)
	if node == nil {
		return
	}
	models := []string{}
	if node.Models != "" {
		models = strings.Split(node.Models, ",")
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
		"node_id":    node.Id,
		"state":      service.ProviderAgentState(node),
		"endpoint":   service.EffectiveProviderEndpoint(node),
		"models":     models,
		"tailnet_ip": node.TailnetIp,
		"last_ok_at": node.LastOkAt,
		"last_error": node.LastError,
	}})
}

func providerAgentNode(c *gin.Context, allowRemoved bool) *model.ProviderNode {
	key := providerBearer(c)
	if key == "" {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", "node_key required")
		return nil
	}
	node, err := model.GetProviderNodeByKeyHash(service.HashProviderToken(key))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		providerAgentError(c, http.StatusServiceUnavailable, "service_unavailable", "node credentials are temporarily unavailable")
		return nil
	}
	if err != nil || (!allowRemoved && node.Status == model.ProviderNodeStatusRevoked) {
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", "unknown node_key")
		return nil
	}
	return node
}

func PublishProviderEndpoint(c *gin.Context) {
	node := providerAgentNode(c, false)
	if node == nil {
		return
	}
	fields, ok := providerAgentFields(c, "type", "url")
	if !ok || fields["type"] == "" || fields["url"] == "" {
		providerAgentError(c, http.StatusBadRequest, "invalid_request", "a JSON object with type and url is required")
		return
	}
	effective, err := service.PublishProviderEndpoint(c.Request.Context(), node.Id, service.ProviderEndpoint{Type: fields["type"], URL: fields["url"]})
	switch {
	case errors.Is(err, service.ErrProviderEnrollInvalid):
		providerAgentError(c, http.StatusUnauthorized, "invalid_credential", "invalid node_key")
	case errors.Is(err, service.ErrProviderEndpointType), errors.Is(err, service.ErrProviderEndpointAddress):
		providerAgentError(c, http.StatusUnprocessableEntity, "invalid_endpoint", err.Error())
	case err != nil:
		common.SysError(common.LogText("provider node %d: publish endpoint: %v", node.Id, err))
		providerAgentError(c, http.StatusServiceUnavailable, "service_unavailable", "endpoint publication is temporarily unavailable")
	default:
		c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"endpoint": effective}})
	}
}
