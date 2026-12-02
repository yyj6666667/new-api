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
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forwardProxy stands in for the gateway's userspace tailscaled: engines are
// reachable only through it. drop simulates an unreachable node by closing
// the connection without an answer.
type forwardProxy struct {
	hits atomic.Int64
	drop atomic.Bool
}

func (p *forwardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.hits.Add(1)
	if p.drop.Load() {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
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

func (f *fakeHeadscale) deletedIds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// fakeEngine is the provider's engine as seen over the tailnet.
type fakeEngine struct {
	mu     sync.Mutex
	key    string
	models []string
	health string // "ok", "loading" (200 like FreeToken) or "draining" (503)
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+e.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/health":
		if e.health == "draining" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = w.Write([]byte(`{"status":"` + e.health + `"}`))
	case "/v1/models":
		// Lists models even while weights are still loading.
		var b strings.Builder
		b.WriteString(`{"object":"list","data":[`)
		for i, m := range e.models {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`{"id":"` + m + `","object":"model"}`)
		}
		b.WriteString(`]}`)
		_, _ = w.Write([]byte(b.String()))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (e *fakeEngine) set(health string, models ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.health, e.models = health, models
}

func channelOf(t *testing.T, id int) *model.Channel {
	t.Helper()
	channel, err := model.GetChannelById(id, true)
	require.NoError(t, err)
	return channel
}

func nodeOf(t *testing.T, id int) *model.ProviderNode {
	t.Helper()
	node, err := model.GetProviderNode(id)
	require.NoError(t, err)
	return node
}

func sweepTimes(n int) {
	for range n {
		SweepProviderNodes(context.Background())
	}
}

func newEnrollToken(t *testing.T, userId int) (string, *model.ProviderNode) {
	t.Helper()
	token, err := NewProviderSecret("dpe_")
	require.NoError(t, err)
	node := &model.ProviderNode{UserId: userId, Name: "rig", EnrollTokenHash: HashProviderToken(token),
		EnrollExpiresAt: common.GetTimestamp() + 600}
	require.NoError(t, model.CreateProviderNode(node))
	return token, node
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
	port, err := strconv.Atoi(enginePort)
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
	setting.Enabled = true
	setting.Models = []operation_setting.ProviderModel{
		{Name: "qwen-test", ParamOverride: `{"temperature":0}`},
		{Name: "smaller-model"},
	}
	setting.EnginePortMin, setting.EnginePortMax = port, port
	setting.ChannelGroup = "community"
	setting.RevenueShare = 0.7
	require.True(t, operation_setting.ProviderNetworkReady())

	// The declared endpoint is checked before any token is looked at.
	assert.ErrorIs(t, ValidateProviderEndpoint(&ProviderEndpoint{Type: "wireguard", Port: port}), ErrProviderEndpointType)
	assert.ErrorIs(t, ValidateProviderEndpoint(&ProviderEndpoint{Type: "tailscale", Port: port + 1}), ErrProviderEndpointPort)
	require.NoError(t, ValidateProviderEndpoint(&ProviderEndpoint{Type: "tailscale", Port: port}))

	ctx := context.Background()
	token, node := newEnrollToken(t, 42)
	request := ProviderEnrollRequest{Endpoint: &ProviderEndpoint{Type: "tailscale", Port: port}, Gpu: "RTX 5090", AgentVersion: "agent/1"}
	first, err := EnrollProviderNode(ctx, token, request)
	require.NoError(t, err)
	assert.Equal(t, node.Id, first.NodeId)
	assert.Equal(t, "https://hs.example", first.Bootstrap.LoginServer)
	assert.Equal(t, ProviderNodeHostname(node.Id), first.Bootstrap.Hostname)
	assert.Equal(t, "hskey-1", first.Bootstrap.AuthKey)
	assert.Equal(t, ProviderEndpoint{Type: "tailscale", Port: port}, first.Endpoint)
	assert.NotEmpty(t, first.NodeKey)
	require.Len(t, hs.keysIssued, 1)
	assert.Equal(t, false, hs.keysIssued[0]["reusable"], "pre-auth keys are single-use")
	assert.Equal(t, []any{ProviderTag}, hs.keysIssued[0]["aclTags"])

	// The response was lost: the same token before the device joins returns
	// the same node and node_key, a new key, and expires the old one.
	again, err := EnrollProviderNode(ctx, token, request)
	require.NoError(t, err)
	assert.Equal(t, first.NodeId, again.NodeId)
	assert.Equal(t, first.NodeKey, again.NodeKey)
	assert.Equal(t, "hskey-2", again.Bootstrap.AuthKey)
	assert.Equal(t, []string{"1"}, hs.expired)
	_, err = EnrollProviderNode(ctx, "dpe_wrong", request)
	assert.ErrorIs(t, err, ErrProviderEnrollInvalid)

	// The device joins with the current key. A replay, even before the
	// sweeper ran, reports token_used and records the device.
	device := headscaleNode{Id: "91", IpAddresses: []string{"fd7a::1", "127.0.0.1"}, Tags: []string{ProviderTag},
		PreAuthKey: &headscalePreAuthKey{Id: "2"}}
	hs.setDevices(device)
	_, err = EnrollProviderNode(ctx, token, request)
	assert.ErrorIs(t, err, ErrProviderEnrollUsed)
	assert.Len(t, hs.keysIssued, 2, "no key is issued for a used token")
	assert.Equal(t, "91", nodeOf(t, node.Id).HeadscaleNodeId)
	_, err = EnrollProviderNode(ctx, token, request)
	assert.ErrorIs(t, err, ErrProviderEnrollUsed)

	// Orphans: a provider device that joined with a replaced or unknown key
	// is deleted; devices of other tags or without a key are left alone.
	hs.setDevices(device,
		headscaleNode{Id: "90", IpAddresses: []string{"127.0.0.3"}, Tags: []string{ProviderTag}, PreAuthKey: &headscalePreAuthKey{Id: "1"}},
		headscaleNode{Id: "93", IpAddresses: []string{"127.0.0.4"}, Tags: []string{ProviderTag}, PreAuthKey: &headscalePreAuthKey{Id: "999"}},
		headscaleNode{Id: "92", IpAddresses: []string{"127.0.0.5"}, Tags: []string{"tag:dibu-gateway"}, PreAuthKey: &headscalePreAuthKey{Id: "998"}},
		headscaleNode{Id: "94", IpAddresses: []string{"127.0.0.6"}, Tags: []string{ProviderTag}},
	)
	engine.key = first.NodeKey
	engine.set("loading", "qwen-test")
	sweepTimes(1)
	assert.ElementsMatch(t, []string{"90", "93"}, hs.deletedIds())
	stored := nodeOf(t, node.Id)
	assert.Equal(t, model.ProviderNodeStatusEnrolled, stored.Status, "a loading engine is not ready")
	assert.Equal(t, "127.0.0.1", stored.TailnetIp, "IPv4 is taken from Headscale")
	assert.Equal(t, "engine not ready: loading", stored.LastError)
	assert.Equal(t, "connecting", ProviderAgentState(stored))

	engine.set("ok", "unlisted-model")
	sweepTimes(1)
	assert.Equal(t, "no catalog model served", nodeOf(t, node.Id).LastError)

	// The gateway's channel cache is loaded before the node's channel exists
	// and is not resynced in this test: approval and health transitions must
	// not depend on it (production runs with the cache on).
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })

	engine.set("ok", "smaller-model", "qwen-test", "unlisted-model")
	sweepTimes(1)
	stored = nodeOf(t, node.Id)
	require.Equal(t, model.ProviderNodeStatusReview, stored.Status)
	assert.Equal(t, "qwen-test,smaller-model", stored.Models, "catalog models only, sorted")
	channel := channelOf(t, stored.ChannelId)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channel.Status, "reviewed nodes do not serve traffic")
	assert.Equal(t, "http://127.0.0.1:"+enginePort, *channel.BaseURL)
	assert.Equal(t, first.NodeKey, channel.Key)
	assert.Equal(t, "qwen-test,smaller-model", channel.Models)
	assert.Equal(t, "community", channel.Group)
	assert.Equal(t, ProviderChannelName(node.Id), channel.Name)
	assert.Equal(t, proxyServer.URL, channel.GetSetting().Proxy, "the channel reaches the node through the tailnet proxy")
	assert.Positive(t, proxy.hits.Load(), "probes go through the tailnet proxy")

	// Different overrides per model apply only to their own model.
	var override map[string]any
	require.NoError(t, common.UnmarshalJsonStr(*channel.ParamOverride, &override))
	for name, want := range map[string]bool{"qwen-test": true, "smaller-model": false} {
		out, err := relaycommon.ApplyParamOverride([]byte(`{"model":"`+name+`","temperature":1}`), override, map[string]any{"model": name})
		require.NoError(t, err)
		assert.Equal(t, want, strings.Contains(string(out), `"temperature":0`), name)
	}

	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status, "review nodes never touch their channel")
	require.NoError(t, model.ApproveProviderNode(node.Id))
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status, "a healthy node serves on approval")
	assert.ErrorIs(t, model.ApproveProviderNode(node.Id), model.ErrProviderNodeStateChanged)
	assert.Equal(t, "online", ProviderAgentState(nodeOf(t, node.Id)))

	// An explicit "not ready" takes the node offline on the next probe.
	engine.set("draining", "qwen-test")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelOf(t, stored.ChannelId).Status)
	assert.Equal(t, "offline", ProviderAgentState(nodeOf(t, node.Id)))
	assert.Equal(t, "engine not ready: draining", nodeOf(t, node.Id).LastError)
	engine.set("ok", "qwen-test", "smaller-model")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelOf(t, stored.ChannelId).Status)
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status, "back after two good probes")

	// An unreachable node goes offline only after three failures.
	proxy.drop.Store(true)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status, "two failures are tolerated")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelOf(t, stored.ChannelId).Status)
	assert.Contains(t, nodeOf(t, node.Id).LastError, "engine unreachable")
	proxy.drop.Store(false)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status)

	// New API disabling the channel after failed requests is honored for a
	// cool-down of fresh consecutive good probes, not undone on the next sweep.
	_, err = model.SetProviderChannelStatus(stored.ChannelId, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled)
	require.NoError(t, err)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelOf(t, stored.ChannelId).Status)
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status)

	// Switching models re-lists the channel; no catalog model takes it offline.
	engine.set("ok", "smaller-model")
	sweepTimes(1)
	channel = channelOf(t, stored.ChannelId)
	assert.Equal(t, "smaller-model", channel.Models)
	assert.Nil(t, channel.ParamOverride, "smaller-model has no override")
	engine.set("ok")
	sweepTimes(1)
	assert.Equal(t, common.ChannelStatusAutoDisabled, channelOf(t, stored.ChannelId).Status)
	assert.Equal(t, "no catalog model served", nodeOf(t, node.Id).LastError)
	engine.set("ok", "qwen-test")
	sweepTimes(2)
	channel = channelOf(t, stored.ChannelId)
	assert.Equal(t, common.ChannelStatusEnabled, channel.Status)
	assert.Equal(t, `{"temperature":0}`, *channel.ParamOverride, "a single model uses its override as is")

	// The channel follows a new tailnet address.
	hs.setDevices(headscaleNode{Id: "91", IpAddresses: []string{"127.0.0.1"}, Tags: []string{ProviderTag},
		PreAuthKey: &headscalePreAuthKey{Id: "2"}})
	model.DB.Model(&model.ProviderNode{}).Where("id = ?", node.Id).Update("tailnet_ip", "127.0.0.9")
	model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("base_url", "http://127.0.0.9:"+enginePort)
	sweepTimes(1)
	assert.Equal(t, "http://127.0.0.1:"+enginePort, *channelOf(t, stored.ChannelId).BaseURL)

	// A manual disable by an administrator is never undone by the sweeper.
	model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("status", common.ChannelStatusManuallyDisabled)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status)
	model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("status", common.ChannelStatusEnabled)

	// Settlement credits the node's owner with the configured share, once
	// per request, only on provider channels; estimated usage is marked.
	settle := func(requestId, channelName string, channelId, quota int, estimated bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(common.RequestIdKey, requestId)
		common.SetContextKey(c, constant.ContextKeyChannelName, channelName)
		RecordProviderEarning(c, channelId, "qwen-test", 120, 30, quota, estimated)
	}
	providerChannel := ProviderChannelName(node.Id)
	settle("req-a", providerChannel, stored.ChannelId, 1001, false)
	settle("req-a", providerChannel, stored.ChannelId, 1001, false)
	settle("req-b", "some-upstream", stored.ChannelId, 500, false)
	settle("req-c", providerChannel, stored.ChannelId, 0, false)
	settle("req-d", providerChannel, stored.ChannelId, 100, true)
	entries, total, err := model.ListProviderEarnings(42, 0, 10)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	byId := map[string]*model.ProviderEarning{}
	for _, e := range entries {
		byId[e.RequestId] = e
	}
	assert.Equal(t, 700, byId["req-a"].Quota, "70% of 1001, truncated")
	assert.Equal(t, node.Id, byId["req-a"].NodeId)
	assert.False(t, byId["req-a"].Estimated)
	assert.True(t, byId["req-d"].Estimated)
	setting.RevenueShare = 1.5
	settle("req-e", providerChannel, stored.ChannelId, 100, false)
	entries, _, err = model.ListProviderEarnings(42, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, entries[0].Quota, "an out-of-range share pays nothing rather than more than the charge")
	setting.RevenueShare = 0.7

	// Revocation disables the channel for good and removes the device; a
	// failed deletion is finished by the orphan sweep.
	hs.failDelete = true
	stored = nodeOf(t, node.Id)
	require.NoError(t, RevokeProviderNode(ctx, stored))
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status)
	assert.Contains(t, hs.expired, "2")
	assert.Equal(t, "removed", ProviderAgentState(nodeOf(t, node.Id)))
	hs.failDelete = false
	sweepTimes(1)
	assert.Contains(t, hs.deletedIds(), "91")
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status,
		"a revoked node's channel stays off")

	// A node revoked right after its device joined, before any sweep matched
	// it, still loses the device.
	token2, node2 := newEnrollToken(t, 43)
	second, err := EnrollProviderNode(ctx, token2, request)
	require.NoError(t, err)
	keyId := strings.TrimPrefix(second.Bootstrap.AuthKey, "hskey-")
	hs.setDevices(headscaleNode{Id: "95", IpAddresses: []string{"127.0.0.7"}, Tags: []string{ProviderTag},
		PreAuthKey: &headscalePreAuthKey{Id: keyId}})
	require.NoError(t, RevokeProviderNode(ctx, nodeOf(t, node2.Id)))
	assert.Contains(t, hs.deletedIds(), "95")
	_, err = EnrollProviderNode(ctx, token2, request)
	assert.ErrorIs(t, err, ErrProviderEnrollInvalid, "a revoked node's token is dead")
}
