package controller

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProviderAgentCredentialAndJSONContract(t *testing.T) {
	old := model.DB
	db, err := gorm.Open(sqlite.Open("file:provider_agent_contract?mode=memory&cache=shared"))
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() { model.DB = old; sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.ProviderNode{}))
	node := &model.ProviderNode{NodeKeyHash: service.HashProviderToken("secret-a"), EnrollTokenHash: service.HashProviderToken("dpe_a"), EnrollExpiresAt: common.GetTimestamp() + 300}
	require.NoError(t, model.CreateProviderNode(node))
	other := &model.ProviderNode{NodeKeyHash: service.HashProviderToken("secret-b")}
	require.NoError(t, model.CreateProviderNode(other))
	router := gin.New()
	router.GET("/agent/requirements", GetProviderRequirements)
	router.GET("/agent/me", GetProviderAgentMe)
	router.PUT("/agent/me/endpoint", PublishProviderEndpoint)
	router.POST("/agent/enroll", EnrollProviderNode)
	do := func(method, path, auth, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		require.Equal(t, status, rec.Code, rec.Body.String())
		return rec
	}
	checkCode := func(rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		var reply struct {
			Success bool
			Error   struct {
				Code    string
				Message string
			}
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &reply))
		require.False(t, reply.Success)
		require.Equal(t, want, reply.Error.Code)
		require.NotEmpty(t, reply.Error.Message)
	}
	rec := do("GET", "/agent/requirements", "", "", 200)
	var reqs struct {
		Data struct {
			SupportedNetworks []string `json:"supported_networks"`
			Models            []any
		}
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &reqs))
	require.Equal(t, []string{"tailscale"}, reqs.Data.SupportedNetworks)
	require.NotNil(t, reqs.Data.Models)
	require.NotContains(t, rec.Body.String(), "engine_port")
	for _, credential := range []string{"", "secret-a", "Basic secret-a", "Bearer  secret-a", "Bearer secret-a another", "Bearer dpe_a"} {
		checkCode(do("GET", "/agent/me", credential, "", 401), "invalid_credential")
	}
	checkCode(do("POST", "/agent/enroll", "", "{}", 401), "invalid_credential")
	checkCode(do("POST", "/agent/enroll", "Bearer dpe_unknown", "{}", 401), "invalid_credential")
	checkCode(do("POST", "/agent/enroll", "Bearer dpe_unknown", "{", 401), "invalid_credential")
	for _, body := range []string{"null", "[]", "{", "{} {}", `{"endpoint":{"port":18080}}`, `{"gpu":null}`} {
		checkCode(do("POST", "/agent/enroll", "Bearer dpe_a", body, 400), "invalid_request")
	}
	rec = do("POST", "/agent/enroll", "Bearer dpe_a", "{}", 503)
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	checkCode(rec, "service_unavailable")
	for _, b := range []string{"null", "{}", "{\"type\":\"tailscale\"}", "{\"type\":\"tailscale\",\"url\":1}"} {
		checkCode(do("PUT", "/agent/me/endpoint", "Bearer secret-a", b, 400), "invalid_request")
	}
	checkCode(do("PUT", "/agent/me/endpoint", "Bearer secret-a", `{"type":"tailscale","url":"http://127.0.0.1:80"}`, 422), "invalid_endpoint")
	rec = do("GET", "/agent/me?node_id="+strconv.Itoa(other.Id), "Bearer secret-a", "", 200)
	var me struct {
		Data struct {
			NodeID   int `json:"node_id"`
			State    string
			Endpoint *model.ProviderEndpoint
		}
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &me))
	require.Equal(t, node.Id, me.Data.NodeID)
	require.Nil(t, me.Data.Endpoint)
	require.NoError(t, model.RevokeProviderNode(node))
	rec = do("GET", "/agent/me", "Bearer secret-a", "", http.StatusOK)
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &me))
	require.Equal(t, "removed", me.Data.State)
	require.Nil(t, me.Data.Endpoint)
	checkCode(do("PUT", "/agent/me/endpoint", "Bearer secret-a", `{"type":"tailscale","url":"http://100.64.0.2:1"}`, 401), "invalid_credential")
}
