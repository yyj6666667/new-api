package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// forwardProxy stands in for the gateway's userspace tailscaled: engines are
// reachable only through it. drop simulates an unreachable node by closing
// the connection without an answer.
type forwardProxy struct {
	target string
	hits   atomic.Int64
	drop   atomic.Bool
}

func (p *forwardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.hits.Add(1)
	if p.drop.Load() {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, p.target+r.URL.Path, r.Body)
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
	mu           sync.Mutex
	nextKey      int
	keysIssued   []map[string]any
	expired      []string
	devices      []headscaleNode
	deleted      []string
	failDelete   bool
	policy       string
	policyWrites []string
	failIssue    bool
	failExpire   bool
}

func (f *fakeHeadscale) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer hs-api-key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/api/v1/policy/check":
		_, _ = w.Write([]byte("{}"))
	case r.Method == http.MethodPut && r.URL.Path == "/api/v1/policy":
		var req providerPolicyRPC
		_ = common.DecodeJson(r.Body, &req)
		f.policy = req.Policy
		f.policyWrites = append(f.policyWrites, req.Policy)
		_, _ = w.Write([]byte("{}"))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/policy":
		data, _ := common.Marshal(providerPolicyRPC{Policy: f.policy, UpdatedAt: "2026-12-02T00:00:00Z"})
		_, _ = w.Write(data)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/preauthkey":
		var body map[string]any
		_ = common.DecodeJson(r.Body, &body)
		f.keysIssued = append(f.keysIssued, body)
		f.nextKey++
		if f.failIssue {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		id := strconv.Itoa(f.nextKey)
		_, _ = w.Write([]byte(`{"preAuthKey":{"id":"` + id + `","key":"hskey-` + id + `"}}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/preauthkey/expire":
		if f.failExpire {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var body map[string]string
		_ = common.DecodeJson(r.Body, &body)
		f.expired = append(f.expired, body["id"])
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/node":
		devices := append([]headscaleNode{{Id: "1", IpAddresses: []string{"100.64.0.1"}, Tags: []string{"tag:dibu-gateway"}}}, f.devices...)
		data, _ := common.Marshal(map[string]any{"nodes": devices})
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
	mu           sync.Mutex
	key          string
	models       []string
	probeEntered chan struct{}
	probeRelease chan struct{}
	health       string // "ok", "loading" (200 like FreeToken) or "draining" (503)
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
		if e.probeEntered != nil {
			close(e.probeEntered)
			e.probeEntered = nil
			<-e.probeRelease
		}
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
	require.NoError(t, model.DB.AutoMigrate(&model.ProviderNode{}, &model.ProviderRelayReceipt{}, &model.Ability{}))
	oldLog := model.LOG_DB
	model.LOG_DB = model.DB
	t.Cleanup(func() { model.LOG_DB = oldLog })

	t.Cleanup(func() {
		if providerLock != nil {
			_ = providerLock.Close()
			providerLock = nil
		}
	})
	oldMaster := common.IsMasterNode
	common.IsMasterNode = true
	defer func() { common.IsMasterNode = oldMaster }()
	policyReady.Store(false)
	t.Cleanup(func() { policyReady.Store(false) })
	socket := filepath.Join(t.TempDir(), "tailscaled.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	t.Setenv("DIBU_PROVIDER_TAILSCALE_SOCKET", socket)
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM provider_nodes")

		model.DB.Exec("DELETE FROM channels")
		model.DB.Exec("DELETE FROM abilities")
	})

	// Local retirement must run even before the coordinator has a lock path
	// or Headscale credentials. The remote cleanup stays pending.
	t.Setenv("DIBU_PROVIDER_LOCK_FILE", "")
	t.Setenv("DIBU_HEADSCALE_URL", "")
	t.Setenv("DIBU_HEADSCALE_API_KEY", "")
	legacyProviderRetired = false
	legacyChannel := &model.Channel{Status: common.ChannelStatusEnabled, Key: "old", Models: "old", Name: "legacy"}
	require.NoError(t, model.DB.Create(legacyChannel).Error)
	legacy := &model.ProviderNode{Status: model.ProviderNodeStatusActive, ChannelId: legacyChannel.Id, EngineKey: "old", Online: true}
	require.NoError(t, model.DB.Create(legacy).Error)
	sweepTimes(1)
	require.Equal(t, model.ProviderNodeStatusRevoked, nodeOf(t, legacy.Id).Status)
	require.True(t, nodeOf(t, legacy.Id).CleanupPending)
	require.Empty(t, channelOf(t, legacyChannel.Id).Key)
	require.Equal(t, legacy.Id, channelOf(t, legacyChannel.Id).ProviderNodeID)
	require.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, legacyChannel.Id).Status)
	t.Setenv("DIBU_PROVIDER_LOCK_FILE", filepath.Join(t.TempDir(), "gateway.lock"))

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
	proxy := &forwardProxy{target: engineServer.URL}
	proxyServer := httptest.NewServer(proxy)
	t.Cleanup(proxyServer.Close)
	t.Setenv("DIBU_PROVIDER_TAILNET_PROXY", "socks5://127.0.0.1:1055")
	proxyURL, err := url.Parse(proxyServer.URL)
	require.NoError(t, err)
	prevSelf := providerSelf
	t.Cleanup(func() { providerSelf = prevSelf })
	providerSelf = func(context.Context) (string, []netip.Addr, error) {
		return "1", []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil
	}
	prevClient, prevProof := providerProbeHTTPClient, providerProve
	t.Cleanup(func() { providerProbeHTTPClient, providerProve = prevClient, prevProof })
	providerProbeHTTPClient = func(int, int64, string) (*http.Client, error) {
		return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}, Timeout: providerProbeTimeout}, nil
	}
	proofFails := false
	providerProve = func(context.Context, int, string, int64, string) error {
		if proofFails {
			return errors.New("no proof")
		}
		return nil
	}
	setting := operation_setting.GetProviderSetting()
	previous := *setting
	t.Cleanup(func() { *setting = previous })
	setting.Enabled = true
	setting.Models = []operation_setting.ProviderModel{
		{Name: "qwen-test", ParamOverride: `{"temperature":0}`},
		{Name: "smaller-model"},
	}
	setting.ChannelGroup = "community"
	setting.RevenueShare = 0.7
	require.True(t, operation_setting.ProviderNetworkReady())

	SweepProviderNodes(context.Background())
	require.True(t, ProviderNetworkReady())
	endpoint := ProviderEndpoint{Type: "tailscale", URL: "http://100.64.0.2:" + enginePort}
	for _, bad := range []string{"http://127.0.0.1:80", "http://example.com:1", "http://100.64.0.2:0", endpoint.URL + "/v1", endpoint.URL + "?", endpoint.URL + "#", "http://usr@100.64.0.2:1", "https://100.64.0.2:443"} {
		_, err := canonicalProviderEndpoint(ProviderEndpoint{Type: "tailscale", URL: bad})
		assert.ErrorIs(t, err, ErrProviderEndpointAddress)
	}
	ctx := context.Background()
	token, node := newEnrollToken(t, 42)
	request := ProviderEnrollRequest{Gpu: "RTX 5090", AgentVersion: "agent/1"}
	first, err := EnrollProviderNode(ctx, token, request)
	require.NoError(t, err)
	assert.Equal(t, node.Id, first.NodeId)
	assert.Equal(t, "https://hs.example", first.Bootstrap.LoginServer)
	assert.Equal(t, ProviderNodeHostname(node.Id), first.Bootstrap.Hostname)
	assert.Equal(t, "hskey-1", first.Bootstrap.AuthKey)
	assert.Nil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))
	assert.NotEmpty(t, first.NodeKey)
	require.Len(t, hs.keysIssued, 1)
	assert.Equal(t, false, hs.keysIssued[0]["reusable"], "pre-auth keys are single-use")
	assert.Equal(t, []any{ProviderTag}, hs.keysIssued[0]["aclTags"])

	// The response was lost: the same token before the device joins returns
	// the same node and node_key, a new key, and expires the old one.
	hs.failExpire = true
	_, err = EnrollProviderNode(ctx, token, request)
	require.Error(t, err)
	require.Len(t, hs.keysIssued, 1)
	hs.failExpire = false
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
	device := headscaleNode{Id: "91", IpAddresses: []string{"fd7a:115c:a1e0::1", "100.64.0.2"}, Tags: []string{ProviderTag},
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
		headscaleNode{Id: "92", IpAddresses: []string{"127.0.0.5"}, Tags: []string{"tag:other"}, PreAuthKey: &headscalePreAuthKey{Id: "998"}},
		headscaleNode{Id: "94", IpAddresses: []string{"127.0.0.6"}, Tags: []string{ProviderTag}},
	)
	_, err = PublishProviderEndpoint(ctx, node.Id, endpoint)
	require.NoError(t, err)
	count := len(hs.policyWrites)
	_, err = PublishProviderEndpoint(ctx, node.Id, endpoint)
	require.NoError(t, err)
	assert.Len(t, hs.policyWrites, count)
	_, err = PublishProviderEndpoint(ctx, node.Id, ProviderEndpoint{Type: "tailscale", URL: "http://100.64.0.99:443"})
	require.ErrorIs(t, err, ErrProviderEndpointAddress)
	assert.Len(t, hs.policyWrites, count)
	assert.NotNil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))
	proofFails = true
	_, err = PublishProviderEndpoint(ctx, node.Id, ProviderEndpoint{Type: "tailscale", URL: "http://100.64.0.2:1"})
	require.Error(t, err)
	assert.Nil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))
	assert.NotContains(t, hs.policy, "100.64.0.2")
	proofFails = false
	_, err = PublishProviderEndpoint(ctx, node.Id, endpoint)
	require.NoError(t, err)
	// Simulate a process restart after publication. The durable URL may
	// become effective again only after a fresh proof on the new gateway.
	beforeRestart := nodeOf(t, node.Id).EndpointGeneration
	closeProviderNetwork()
	proofFails = true
	sweepTimes(1)
	require.Nil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))
	require.NotContains(t, hs.policy, "100.64.0.2")
	proofFails = false
	_, err = PublishProviderEndpoint(ctx, node.Id, endpoint)
	require.NoError(t, err)
	assert.Greater(t, nodeOf(t, node.Id).EndpointGeneration, beforeRestart)
	engine.key = first.NodeKey
	engine.set("loading", "qwen-test")
	sweepTimes(1)
	assert.ElementsMatch(t, []string{"90", "93"}, hs.deletedIds())
	stored := nodeOf(t, node.Id)
	assert.Equal(t, model.ProviderNodeStatusEnrolled, stored.Status, "a loading engine is not ready")
	assert.Equal(t, "100.64.0.2", stored.TailnetIp, "IPv4 is taken from Headscale")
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
	assert.Equal(t, endpoint.URL, *channel.BaseURL)
	assert.Equal(t, first.NodeKey, channel.Key)
	assert.Equal(t, "qwen-test,smaller-model", channel.Models)
	assert.Equal(t, "community", channel.Group)
	assert.Equal(t, ProviderChannelName(node.Id), channel.Name)
	assert.Empty(t, channel.GetSetting().Proxy)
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
	require.NoError(t, ApproveProviderNode(node.Id))
	assert.Equal(t, common.ChannelStatusEnabled, channelOf(t, stored.ChannelId).Status, "a healthy node serves on approval")
	assert.ErrorIs(t, ApproveProviderNode(node.Id), model.ErrProviderNodeStateChanged)
	assert.Equal(t, "online", ProviderAgentState(nodeOf(t, node.Id)))
	changed, err := model.SetProviderChannelStatus(stored.ChannelId, []int{common.ChannelStatusEnabled}, common.ChannelStatusManuallyDisabled)
	require.NoError(t, err)
	require.True(t, changed)
	assert.True(t, nodeOf(t, node.Id).Online, "the engine is healthy while scheduling is disabled")
	assert.Equal(t, "offline", ProviderAgentState(nodeOf(t, node.Id)))
	changed, err = model.SetProviderChannelStatus(stored.ChannelId, []int{common.ChannelStatusManuallyDisabled}, common.ChannelStatusEnabled)
	require.NoError(t, err)
	require.True(t, changed)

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

	// A failed write of a newly observed model list must withdraw the old
	// generation before any further customer work can use its stale models.
	const callback = "provider_test:fail_model_persistence"
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		fields, ok := tx.Statement.Dest.(map[string]any)
		if ok && fields["models"] == "smaller-model" && tx.Statement.Table == "provider_nodes" {
			tx.AddError(errors.New("model write failed"))
		}
	}))
	engine.set("ok", "smaller-model")
	sweepTimes(1)
	require.Nil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))
	require.Empty(t, channelOf(t, stored.ChannelId).Models)
	require.NotContains(t, hs.policy, "100.64.0.2")
	require.NoError(t, model.DB.Callback().Update().Remove(callback))
	sweepTimes(2)
	require.NotNil(t, EffectiveProviderEndpoint(nodeOf(t, node.Id)))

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

	// When the former address disappears, do not follow it to another peer.
	hs.setDevices(headscaleNode{Id: "91", IpAddresses: []string{"100.64.0.3"}, Tags: []string{ProviderTag}, PreAuthKey: &headscalePreAuthKey{Id: "2"}})
	sweepTimes(1)
	assert.Empty(t, nodeOf(t, node.Id).EffectiveEndpoint)
	assert.Equal(t, "", *channelOf(t, stored.ChannelId).BaseURL)
	hs.setDevices(device)
	_, err = PublishProviderEndpoint(ctx, node.Id, endpoint)
	require.NoError(t, err)
	sweepTimes(2)

	// A manual disable by an administrator is never undone by the sweeper.
	model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("status", common.ChannelStatusManuallyDisabled)
	sweepTimes(2)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status)
	model.DB.Model(&model.Channel{}).Where("id = ?", stored.ChannelId).Update("status", common.ChannelStatusEnabled)

	// Revocation disables the channel for good and removes the device; a
	// failed deletion is finished by the orphan sweep.
	hs.failDelete = true
	stored = nodeOf(t, node.Id)
	entered, release := make(chan struct{}), make(chan struct{})
	engine.mu.Lock()
	engine.probeEntered, engine.probeRelease = entered, release
	engine.mu.Unlock()
	done := make(chan struct{})
	go func() { sweepProviderNode(ctx, stored.Id, 0); close(done) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("probe did not start")
	}
	revokeErr := RevokeProviderNode(ctx, stored)
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stale probe did not finish")
	}
	require.Error(t, revokeErr)
	pendingCleanup := nodeOf(t, node.Id)
	require.True(t, pendingCleanup.CleanupPending)
	require.Equal(t, "2", pendingCleanup.HeadscaleKeyId)
	require.Equal(t, "91", pendingCleanup.HeadscaleNodeId)
	require.Empty(t, pendingCleanup.Models)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channelOf(t, stored.ChannelId).Status)
	assert.Contains(t, hs.expired, "2")
	assert.Equal(t, "removed", ProviderAgentState(nodeOf(t, node.Id)))
	hs.failDelete = false
	// Leave evidence for a human to reconcile a device whose ownership changed.
	hs.setDevices(headscaleNode{Id: "91", Tags: []string{"tag:dibu-gateway"}})
	require.Error(t, cleanupRevokedProvider(ctx, pendingCleanup))
	require.NotContains(t, hs.deletedIds(), "91")
	require.True(t, nodeOf(t, node.Id).CleanupPending)
	hs.setDevices(device)
	require.NoError(t, model.DB.Model(pendingCleanup).Update("issuing_until", common.GetTimestamp()+3600).Error)
	sweepTimes(1)
	assert.Contains(t, hs.deletedIds(), "91")
	require.True(t, nodeOf(t, node.Id).CleanupPending, "the issuance deadline still permits an unknown key to join")
	require.Equal(t, "2", nodeOf(t, node.Id).HeadscaleKeyId)
	require.NoError(t, model.DB.Model(pendingCleanup).Update("issuing_until", 0).Error)
	sweepTimes(1)
	removed := nodeOf(t, node.Id)
	require.False(t, removed.CleanupPending)
	require.Empty(t, removed.HeadscaleNodeId)
	require.Empty(t, removed.HeadscaleKeyId)
	require.Equal(t, stored.NodeKeyHash, removed.NodeKeyHash)
	require.Equal(t, "removed", ProviderAgentState(removed))
	t.Run("repeat removal after replacing Headscale", func(t *testing.T) {
		var calls atomic.Int64
		replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer replacement.Close()
		t.Setenv("DIBU_HEADSCALE_URL", replacement.URL)
		require.NoError(t, RevokeProviderNode(ctx, stored), "even a stale caller reloads the completed removal")
		retryProviderCleanup(ctx)
		require.Zero(t, calls.Load(), "old control-plane IDs must never reach the new instance")
	})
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

func TestProviderHealthRequiresExplicitOK(t *testing.T) {
	old := providerProbeHTTPClient
	t.Cleanup(func() { providerProbeHTTPClient = old })
	for _, body := range []string{"", "ready", "{}", "null", `{"status":null}`, `{"status":"loading"}`, `{"status":"ready"}`} {
		t.Run(body, func(t *testing.T) {
			var listed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/health" {
					listed.Store(true)
				}
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			providerProbeHTTPClient = func(int, int64, string) (*http.Client, error) { return server.Client(), nil }
			result := probeProviderEngine(context.Background(), &model.ProviderNode{EffectiveEndpoint: server.URL, EngineKey: "test"})
			require.Error(t, result.err)
			require.True(t, result.explicit)
			require.False(t, listed.Load())
		})
	}
}
