package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forwardProxy stands in for the gateway's userspace tailscaled: engines are
// reachable only through it, and it counts what it forwards.
type forwardProxy struct{ hits atomic.Int64 }

func (p *forwardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.hits.Add(1)
	out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	out.Header = r.Header.Clone()
	resp, err := (&http.Transport{Proxy: nil}).RoundTrip(out)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// fakeHeadscale implements the Headscale API calls the gateway makes.
type fakeHeadscale struct {
	mu         sync.Mutex
	nextKey    int
	keysIssued []map[string]any
	expired    []string
	devices    []headscaleNode
	deleted    []string
	failDelete bool
}

func (f *fakeHeadscale) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer hs-api-key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/preauthkey":
		var body map[string]any
		_ = common.DecodeJson(r.Body, &body)
		f.keysIssued = append(f.keysIssued, body)
		f.nextKey++
		id := strconv.Itoa(f.nextKey)
		_, _ = w.Write([]byte(`{"preAuthKey":{"id":"` + id + `","key":"hskey-` + id + `"}}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/preauthkey/expire":
		var body map[string]string
		_ = common.DecodeJson(r.Body, &body)
		f.expired = append(f.expired, body["id"])
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/node":
		data, _ := common.Marshal(map[string]any{"nodes": f.devices})
		_, _ = w.Write(data)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/node/"):
		if f.failDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/node/")
		f.deleted = append(f.deleted, id)
		kept := f.devices[:0]
		for _, d := range f.devices {
			if d.Id != id {
				kept = append(kept, d)
			}
		}
		f.devices = kept
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeHeadscale) setDevices(devices ...headscaleNode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices = devices
}

// fakeEngine is the provider's engine as seen over the tailnet.
type fakeEngine struct {
	mu      sync.Mutex
	key     string
	model   string
	healthy bool
	loading bool
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.healthy {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/health":
		// Like FreeToken: 200 while loading, with the phase in the body.
		status := "ok"
		if e.loading {
			status = "loading"
		}
		_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
	case "/v1/models":
		if r.Header.Get("Authorization") != "Bearer "+e.key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Lists the model even while weights are still loading.
		_, _ = w.Write([]byte(`{"data":[{"id":"` + e.model + `"}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (e *fakeEngine) set(healthy bool, modelName string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.healthy, e.model = healthy, modelName
}

func channelStatus(t *testing.T, id int) int {
	t.Helper()
	channel, err := model.GetChannelById(id, false)
	require.NoError(t, err)
	return channel.Status
}

func sweepTimes(n int) {
	for range n {
		SweepProviderNodes(context.Background())
	}
}

func TestProviderNodeLifecycle(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.ProviderNode{}, &model.ProviderEarning{}, &model.Ability{}))
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM provider_nodes")
		model.DB.Exec("DELETE FROM provider_earnings")
		model.DB.Exec("DELETE FROM channels")
		model.DB.Exec("DELETE FROM abilities")
	})

	hs := &fakeHeadscale{}
	hsServer := httptest.NewServer(hs)
	t.Cleanup(hsServer.Close)
	engine := &fakeEngine{}
	engineServer := httptest.NewServer(engine)
	t.Cleanup(engineServer.Close)
	_, enginePort, err := net.SplitHostPort(engineServer.Listener.Addr().String())
	require.NoError(t, err)

	t.Setenv("DIBU_HEADSCALE_URL", hsServer.URL)
	t.Setenv("DIBU_HEADSCALE_API_KEY", "hs-api-key")
	t.Setenv("DIBU_HEADSCALE_USER", "1")
	t.Setenv("DIBU_PROVIDER_LOGIN_SERVER", "https://hs.example")
	proxy := &forwardProxy{}
	proxyServer := httptest.NewServer(proxy)
	t.Cleanup(proxyServer.Close)
	t.Setenv("DIBU_PROVIDER_TAILNET_PROXY", proxyServer.URL)
	setting := operation_setting.GetProviderSetting()
	previous := *setting
	t.Cleanup(func() { *setting = previous })
	port, err := strconv.Atoi(enginePort)
	require.NoError(t, err)
	setting.Enabled = true
	setting.Models = []operation_setting.ProviderModel{
		{Name: "qwen-test", ParamOverride: `{"temperature":0}`},
		{Name: "smaller-model"},
	}
	setting.EnginePortMin, setting.EnginePortMax = port, port
	setting.ChannelGroup = "community"
	setting.RevenueShare = 0.7
	require.True(t, operation_setting.ProviderNetworkReady())

	// Enrollment redeems the one-time token exactly once.
	token, err := NewProviderSecret("dpe_")
	require.NoError(t, err)
	node := &model.ProviderNode{UserId: 42, Name: "rig", EnrollTokenHash: HashProviderToken(token),
		EnrollExpiresAt: common.GetTimestamp() + 600}
	require.NoError(t, model.CreateProviderNode(node))

	request := ProviderEnrollRequest{Token: token, Model: "qwen-test", Port: port, Gpu: "RTX 5090", AgentVersion: "0.1.0"}

	// A model outside the catalog or a port outside the range is rejected
	// before the token is touched, so the deployer can fix it and retry.
	bad := request
	bad.Model = "not-in-catalog"
	_, err = EnrollProviderNode(context.Background(), bad)
	assert.ErrorIs(t, err, ErrProviderEnrollModel)
	bad = request
	bad.Port = port + 1
	_, err = EnrollProviderNode(context.Background(), bad)
	assert.ErrorIs(t, err, ErrProviderEnrollPort)
	assert.Empty(t, hs.keysIssued)

	enrollment, err := EnrollProviderNode(context.Background(), request)
	require.NoError(t, err)
	assert.Equal(t, node.Id, enrollment.NodeId)
	assert.Equal(t, "https://hs.example", enrollment.LoginServer)
	assert.Equal(t, "hskey-1", enrollment.AuthKey)
	assert.Equal(t, "qwen-test", enrollment.Engine.Model)
	assert.Equal(t, port, enrollment.Engine.Port)
	assert.NotEmpty(t, enrollment.Engine.Key)
	require.Len(t, hs.keysIssued, 1)
	assert.Equal(t, false, hs.keysIssued[0]["reusable"], "pre-auth keys are single-use")
	assert.Equal(t, []any{ProviderTag}, hs.keysIssued[0]["aclTags"])

	_, err = EnrollProviderNode(context.Background(), request)
	assert.ErrorIs(t, err, ErrProviderEnrollInvalid, "replay is rejected")
	wrong := request
	wrong.Token = "dpe_wrong"
	_, err = EnrollProviderNode(context.Background(), wrong)
	assert.ErrorIs(t, err, ErrProviderEnrollInvalid)
	assert.Len(t, hs.keysIssued, 1, "rejected tokens never reach Headscale")

	engine.key = enrollment.Engine.Key
	engine.set(true, "qwen-test")
	engine.loading = true

	// A device is matched only by the pre-auth key this gateway issued, and
	// only while it carries the provider tag.
	hs.setDevices(
		headscaleNode{Id: "90", IpAddresses: []string{"127.0.0.2"}, Tags: []string{ProviderTag},
			PreAuthKey: &headscalePreAuthKey{Id: "999"}},
		headscaleNode{Id: "91", IpAddresses: []string{"fd7a::1", "127.0.0.1"}, Tags: []string{"tag:other"},
			PreAuthKey: &headscalePreAuthKey{Id: "1"}},
	)
	sweepTimes(1)
	stored, err := model.GetProviderNode(node.Id)
	require.NoError(t, err)
	assert.Equal(t, model.ProviderNodeStatusEnrolled, stored.Status)
	assert.Empty(t, stored.TailnetIp)
	assert.Contains(t, stored.LastError, "not joined")

	hs.setDevices(headscaleNode{Id: "91", IpAddresses: []string{"fd7a::1", "127.0.0.1"},
		Tags: []string{ProviderTag}, PreAuthKey: &headscalePreAuthKey{Id: "1"}})
	sweepTimes(2)
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	assert.Equal(t, model.ProviderNodeStatusEnrolled, stored.Status, "a loading engine is not ready")
	assert.Contains(t, stored.LastError, "engine not ready: loading")

	engine.mu.Lock()
	engine.loading = false
	engine.mu.Unlock()
	// The gateway's channel cache is loaded before the node's channel exists
	// and is not resynced in this test: approval and health transitions must
	// not depend on it (production runs with the cache on).
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
	sweepTimes(1)
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	require.Equal(t, model.ProviderNodeStatusReview, stored.Status)
	assert.Equal(t, "127.0.0.1", stored.TailnetIp, "IPv4 is taken from Headscale")
	channel, err := model.GetChannelById(stored.ChannelId, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channel.Status, "reviewed nodes do not serve traffic")
	assert.Equal(t, "http://127.0.0.1:"+enginePort, *channel.BaseURL)
	assert.Equal(t, enrollment.Engine.Key, channel.Key)
	assert.Equal(t, "qwen-test", channel.Models)
	assert.Equal(t, "community", channel.Group)
	assert.Equal(t, `{"temperature":0}`, *channel.ParamOverride, "param override comes from the catalog entry")
	assert.Equal(t, proxyServer.URL, channel.GetSetting().Proxy, "the channel reaches the node through the tailnet proxy")
	assert.Positive(t, proxy.hits.Load(), "probes go through the tailnet proxy")

	// Review nodes track health but never touch their channel.
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelStatus(t, stored.ChannelId))

	require.NoError(t, ApproveProviderNode(node.Id))
	assert.Equal(t, common.ChannelStatusEnabled, channelStatus(t, stored.ChannelId), "a healthy node serves on approval")
	assert.ErrorIs(t, ApproveProviderNode(node.Id), model.ErrProviderNodeStateChanged)

	// Settlement credits the node's owner with the configured share, once
	// per request; other channels and free requests credit nothing.
	settle := func(requestId string, channelId, quota int) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(common.RequestIdKey, requestId)
		RecordProviderEarning(c, channelId, "qwen-test", 120, 30, quota)
	}
	settle("req-a", stored.ChannelId, 1001)
	settle("req-a", stored.ChannelId, 1001)
	settle("req-b", stored.ChannelId+1000, 500)
	settle("req-c", stored.ChannelId, 0)
	entries, total, err := model.ListProviderEarnings(42, 0, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, "req-a", entries[0].RequestId)
	assert.Equal(t, node.Id, entries[0].NodeId)
	assert.Equal(t, 1001, entries[0].CustomerQuota)
	assert.Equal(t, 700, entries[0].Quota, "70% of 1001, truncated")
	assert.Equal(t, 150, entries[0].PromptTokens+entries[0].CompletionTokens)
	setting.RevenueShare = 1.5
	settle("req-d", stored.ChannelId, 100)
	entries, _, err = model.ListProviderEarnings(42, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, entries[0].Quota, "an out-of-range share pays nothing rather than more than the charge")
	setting.RevenueShare = 0.7

	// Offline after three failed probes; back after two good ones.
	engine.set(false, "qwen-test")
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusEnabled, channelStatus(t, stored.ChannelId), "two failures are tolerated")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelStatus(t, stored.ChannelId))
	engine.set(true, "qwen-test")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelStatus(t, stored.ChannelId))
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusEnabled, channelStatus(t, stored.ChannelId))

	// An engine serving another model counts as unhealthy.
	engine.set(true, "smaller-model")
	sweepTimes(3)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelStatus(t, stored.ChannelId))
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	assert.Contains(t, stored.LastError, "does not serve qwen-test")
	engine.set(true, "qwen-test")
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusEnabled, channelStatus(t, stored.ChannelId))

	// A manual disable by an administrator is never undone by the sweeper.
	setStatus := func(status int) {
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("status", status).Error)
	}
	setStatus(common.ChannelStatusManuallyDisabled)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelStatus(t, stored.ChannelId))
	setStatus(common.ChannelStatusEnabled)

	// Revocation disables the channel for good; a failed device deletion is
	// retried by the sweeper.
	hs.failDelete = true
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	require.NoError(t, RevokeProviderNode(context.Background(), stored))
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelStatus(t, stored.ChannelId))
	assert.Contains(t, hs.expired, "1")
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	assert.Equal(t, model.ProviderNodeStatusRevoked, stored.Status)
	assert.Equal(t, "91", stored.HeadscaleNodeId, "device id kept until deletion succeeds")

	hs.failDelete = false
	sweepTimes(2)
	assert.Equal(t, []string{"91"}, hs.deleted)
	stored, err = model.GetProviderNode(node.Id)
	require.NoError(t, err)
	assert.Empty(t, stored.HeadscaleNodeId)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelStatus(t, stored.ChannelId),
		"a revoked node's channel stays off even while its engine is healthy")
}
