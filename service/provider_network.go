package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
)

// Provider network: individual users contribute GPU nodes that join the
// platform's Headscale tailnet. The deployer on the node serves catalog
// models and enrolls once. The gateway owns every fact it routes on: it
// matches the Headscale device to the pre-auth key it issued, probes the
// engine itself over the tailnet, reads the served models from the engine,
// and drives the node's New API channel from those probes.

const (
	ProviderTag               = "tag:dibu-provider"
	providerSweepInterval     = 15 * time.Second
	providerProbeTimeout      = 4 * time.Second
	providerFailuresToOffline = 3
	providerSuccessesToOnline = 2
	providerAuthKeyTTL        = 15 * time.Minute
	providerProbeConcurrency  = 16
	ProviderEndpointTailscale = "tailscale"
	providerChannelTag        = "dibu-provider"
)

var headscaleClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

// providerProbeClient reaches node engines: through the configured tailnet
// proxy, or directly when the gateway host routes the tailnet itself. Never
// through an ambient proxy from the environment, and never following a
// redirect. Probes are infrequent, so connections are not kept alive and a
// client per probe holds nothing open.
func providerProbeClient() *http.Client {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	if proxy := operation_setting.GetHeadscaleConfig().TailnetProxy; proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{
		Timeout:       providerProbeTimeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ---- secrets ----

// NewProviderSecret returns a random URL-safe secret with a readable prefix.
func NewProviderSecret(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func HashProviderToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ---- Headscale API ----

type headscalePreAuthKey struct {
	Id  string `json:"id"`
	Key string `json:"key"`
}

type headscaleNode struct {
	Id          string               `json:"id"`
	IpAddresses []string             `json:"ipAddresses"`
	Online      bool                 `json:"online"`
	Tags        []string             `json:"tags"`
	PreAuthKey  *headscalePreAuthKey `json:"preAuthKey"`
}

func (d headscaleNode) preAuthKeyId() string {
	if d.PreAuthKey == nil {
		return ""
	}
	return d.PreAuthKey.Id
}

func headscaleDo(ctx context.Context, method, path string, body any, out any) error {
	cfg := operation_setting.GetHeadscaleConfig()
	var reader io.Reader
	if body != nil {
		data, err := common.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.URL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := headscaleClient.Do(req)
	if err != nil {
		return fmt.Errorf("headscale %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("headscale %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return common.Unmarshal(data, out)
}

// CreateProviderAuthKey issues a single-use, short-lived, provider-tagged key.
func CreateProviderAuthKey(ctx context.Context) (*headscalePreAuthKey, error) {
	var resp struct {
		PreAuthKey headscalePreAuthKey `json:"preAuthKey"`
	}
	err := headscaleDo(ctx, http.MethodPost, "/api/v1/preauthkey", map[string]any{
		"user":       operation_setting.GetHeadscaleConfig().User,
		"reusable":   false,
		"ephemeral":  false,
		"expiration": time.Now().Add(providerAuthKeyTTL).UTC().Format(time.RFC3339),
		"aclTags":    []string{ProviderTag},
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.PreAuthKey.Id == "" || resp.PreAuthKey.Key == "" {
		return nil, errors.New("headscale returned an empty pre-auth key")
	}
	return &resp.PreAuthKey, nil
}

func expireProviderAuthKey(ctx context.Context, id string) error {
	return headscaleDo(ctx, http.MethodPost, "/api/v1/preauthkey/expire", map[string]any{"id": id}, nil)
}

func listHeadscaleNodes(ctx context.Context) ([]headscaleNode, error) {
	var resp struct {
		Nodes []headscaleNode `json:"nodes"`
	}
	err := headscaleDo(ctx, http.MethodGet, "/api/v1/node", nil, &resp)
	return resp.Nodes, err
}

func deleteHeadscaleNode(ctx context.Context, id string) error {
	return headscaleDo(ctx, http.MethodDelete, "/api/v1/node/"+url.PathEscape(id), nil, nil)
}

// findProviderDevice returns the provider-tagged device that joined with the
// given pre-auth key.
func findProviderDevice(devices []headscaleNode, keyId string) (headscaleNode, bool) {
	if keyId == "" {
		return headscaleNode{}, false
	}
	for _, d := range devices {
		if d.preAuthKeyId() == keyId && slices.Contains(d.Tags, ProviderTag) {
			return d, true
		}
	}
	return headscaleNode{}, false
}

// ---- enrollment ----

type ProviderEndpoint struct {
	Type string `json:"type"`
	Port int    `json:"port"`
}

type ProviderEnrollRequest struct {
	Endpoint     *ProviderEndpoint `json:"endpoint"`
	Gpu          string            `json:"gpu"`
	AgentVersion string            `json:"agent_version"`
}

type ProviderBootstrap struct {
	LoginServer string `json:"login_server"`
	Hostname    string `json:"hostname"`
	AuthKey     string `json:"auth_key"`
}

type ProviderEnrollment struct {
	NodeId    int               `json:"node_id"`
	NodeKey   string            `json:"node_key"`
	Endpoint  ProviderEndpoint  `json:"endpoint"`
	Bootstrap ProviderBootstrap `json:"bootstrap"`
}

var (
	ErrProviderEnrollInvalid  = errors.New("invalid or expired enrollment token")
	ErrProviderEnrollUsed     = errors.New("enrollment token already used: the node has joined the tailnet")
	ErrProviderEndpointType   = errors.New("unsupported endpoint type")
	ErrProviderEndpointPort   = errors.New("port is outside the allowed engine port range")
	ErrProviderEnrollConflict = errors.New("a concurrent enrollment with the same token won, retry")
)

// ValidateProviderEndpoint checks a declared endpoint against the platform
// settings; it runs before the token is looked at, so a deployer can fix the
// declaration and retry with the same token.
func ValidateProviderEndpoint(e *ProviderEndpoint) error {
	if e.Type != ProviderEndpointTailscale {
		return ErrProviderEndpointType
	}
	setting := operation_setting.GetProviderSetting()
	if e.Port < setting.EnginePortMin || e.Port > setting.EnginePortMax {
		return ErrProviderEndpointPort
	}
	return nil
}

// EnrollProviderNode redeems an enrollment token. Until the node's device has
// joined the tailnet the same token may be redeemed again (the deployer lost
// the response): it returns the same node and node_key with a fresh pre-auth
// key and expires the previous one, so only one key can ever join. Once the
// device joined, the token reports ErrProviderEnrollUsed.
func EnrollProviderNode(ctx context.Context, token string, req ProviderEnrollRequest) (*ProviderEnrollment, error) {
	now := common.GetTimestamp()
	node, err := model.GetProviderNodeByTokenHash(HashProviderToken(token))
	if err != nil || node.Status == model.ProviderNodeStatusRevoked || node.EnrollExpiresAt <= now {
		return nil, ErrProviderEnrollInvalid
	}
	if node.HeadscaleNodeId != "" {
		return nil, ErrProviderEnrollUsed
	}
	if node.HeadscaleKeyId != "" {
		// The sweeper may not have matched a device that already joined with
		// the current key; never replace a key that is in use.
		devices, err := listHeadscaleNodes(ctx)
		if err != nil {
			return nil, err
		}
		if device, ok := findProviderDevice(devices, node.HeadscaleKeyId); ok {
			ip := firstIPv4(device.IpAddresses)
			_ = model.SetProviderNodeTailnet(node, device.Id, ip, providerBaseURL(ip, node.EnginePort))
			return nil, ErrProviderEnrollUsed
		}
	}
	key, err := CreateProviderAuthKey(ctx)
	if err != nil {
		return nil, err
	}
	nodeKey := node.EngineKey
	if nodeKey == "" {
		if nodeKey, err = NewProviderSecret(""); err != nil {
			return nil, err
		}
	}
	err = model.RedeemProviderNode(node, now, key.Id, nodeKey, HashProviderToken(nodeKey), req.Endpoint.Port,
		clampProviderText(req.Gpu, 255), clampProviderText(req.AgentVersion, 32))
	if err != nil {
		if expErr := expireProviderAuthKey(ctx, key.Id); expErr != nil {
			common.SysError(common.LogText("provider node %d: failed to expire unused pre-auth key: %v", node.Id, expErr))
		}
		if errors.Is(err, model.ErrProviderNodeStateChanged) {
			return nil, ErrProviderEnrollConflict
		}
		return nil, err
	}
	if node.HeadscaleKeyId != "" {
		if err := expireProviderAuthKey(ctx, node.HeadscaleKeyId); err != nil {
			// The orphan sweep deletes any device that joins with it anyway.
			common.SysError(common.LogText("provider node %d: failed to expire replaced pre-auth key: %v", node.Id, err))
		}
	}
	return &ProviderEnrollment{
		NodeId:   node.Id,
		NodeKey:  nodeKey,
		Endpoint: ProviderEndpoint{Type: ProviderEndpointTailscale, Port: req.Endpoint.Port},
		Bootstrap: ProviderBootstrap{
			LoginServer: operation_setting.GetHeadscaleConfig().LoginServer,
			Hostname:    ProviderNodeHostname(node.Id),
			AuthKey:     key.Key,
		},
	}, nil
}

func ProviderNodeHostname(id int) string { return "dibu-node-" + strconv.Itoa(id) }

func providerBaseURL(ip string, port int) string {
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(port))
}

// clampProviderText bounds deployer-supplied display text to a column width
// without leaving a split UTF-8 sequence.
func clampProviderText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// ProviderAgentState names a node's stage for deployers.
func ProviderAgentState(node *model.ProviderNode) string {
	switch node.Status {
	case model.ProviderNodeStatusPending, model.ProviderNodeStatusEnrolled:
		return "connecting"
	case model.ProviderNodeStatusReview:
		return "review"
	case model.ProviderNodeStatusActive:
		if node.Online {
			return "online"
		}
		return "offline"
	default:
		return "removed"
	}
}

// ---- revocation ----

// RevokeProviderNode stops a node for good: node and channel change in one
// transaction, then its pre-auth key is expired and its device deleted. A
// device that cannot be deleted now, or that was never matched, is deleted by
// the sweeper's orphan pass because its key no longer belongs to a live node.
func RevokeProviderNode(ctx context.Context, node *model.ProviderNode) error {
	if err := model.RevokeProviderNode(node); err != nil {
		return err
	}
	if node.HeadscaleKeyId == "" {
		return nil
	}
	_ = expireProviderAuthKey(ctx, node.HeadscaleKeyId)
	deviceId := node.HeadscaleNodeId
	if deviceId == "" {
		if devices, err := listHeadscaleNodes(ctx); err == nil {
			if device, ok := findProviderDevice(devices, node.HeadscaleKeyId); ok {
				deviceId = device.Id
			}
		}
	}
	if deviceId != "" {
		if err := deleteHeadscaleNode(ctx, deviceId); err != nil {
			common.SysError(common.LogText("provider node %d: delete headscale device: %v", node.Id, err))
		}
	}
	return nil
}

// ---- sweeper ----

var (
	providerSweepOnce    sync.Once
	providerSweepRunning atomic.Bool
)

func StartProviderNetworkSweeper() {
	providerSweepOnce.Do(func() {
		if !common.IsMasterNode {
			return
		}
		gopool.Go(func() {
			ticker := time.NewTicker(providerSweepInterval)
			defer ticker.Stop()
			for range ticker.C {
				if operation_setting.ProviderNetworkReady() {
					SweepProviderNodes(context.Background())
				}
			}
		})
	})
}

// SweepProviderNodes runs one pass: delete orphan devices, match devices,
// probe engines, move nodes to review, and drive channels of active nodes.
func SweepProviderNodes(ctx context.Context) {
	if !providerSweepRunning.CompareAndSwap(false, true) {
		return
	}
	defer providerSweepRunning.Store(false)

	// Devices first, then nodes: a device can only have joined with a key
	// that was committed to the database before it was handed out, so every
	// legitimate device in this list has its key in the node list below.
	devices, err := listHeadscaleNodes(ctx)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("provider sweep: list headscale nodes: %v", err))
		return
	}
	nodes, err := model.ListSweepProviderNodes()
	if err != nil {
		return
	}
	liveKeys := make(map[string]bool, len(nodes))
	liveDevices := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		liveKeys[node.HeadscaleKeyId] = node.HeadscaleKeyId != ""
		liveDevices[node.HeadscaleNodeId] = node.HeadscaleNodeId != ""
	}
	for _, d := range devices {
		keyId := d.preAuthKeyId()
		// Only provider devices with a known key are ever deleted.
		if !slices.Contains(d.Tags, ProviderTag) || keyId == "" || liveKeys[keyId] || liveDevices[d.Id] {
			continue
		}
		if err := deleteHeadscaleNode(ctx, d.Id); err != nil {
			logger.LogWarn(ctx, common.LogText("provider sweep: delete orphan device %s: %v", d.Id, err))
		}
	}

	// Probes are independent per node; bound concurrency so offline nodes
	// (each costing a probe timeout) cannot stretch a pass.
	sem := make(chan struct{}, providerProbeConcurrency)
	var wg sync.WaitGroup
	for _, node := range nodes {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			sweepProviderNode(ctx, node, devices)
		})
	}
	wg.Wait()
}

func sweepProviderNode(ctx context.Context, node *model.ProviderNode, devices []headscaleNode) {
	// Match the device to the key this gateway issued; never trust a claimed IP.
	ip := ""
	if device, ok := findProviderDevice(devices, node.HeadscaleKeyId); ok {
		ip = firstIPv4(device.IpAddresses)
		if device.Id != node.HeadscaleNodeId || ip != node.TailnetIp {
			if err := model.SetProviderNodeTailnet(node, device.Id, ip, providerBaseURL(ip, node.EnginePort)); err != nil {
				return
			}
			node.HeadscaleNodeId, node.TailnetIp = device.Id, ip
		}
	}

	now := common.GetTimestamp()
	probe := providerProbe{err: errors.New("node has not joined the tailnet")}
	if ip != "" {
		probe = probeProviderEngine(ctx, node, ip)
	}
	errText := ""
	if probe.err != nil {
		errText = probe.err.Error()
	}
	if err := model.RecordProviderNodeProbe(node, probe.err == nil, probe.explicit, errText, providerFailuresToOffline, now); err != nil {
		return
	}
	if probe.err == nil && strings.Join(probe.models, ",") != node.Models {
		if err := model.SetProviderNodeModels(node, probe.models, providerParamOverride(probe.models)); err != nil {
			logger.LogWarn(ctx, common.LogText("provider node %d: update models: %v", node.Id, err))
			return
		}
		node.Models = strings.Join(probe.models, ",")
	}

	switch node.Status {
	case model.ProviderNodeStatusEnrolled:
		if probe.err == nil {
			promoteProviderNode(ctx, node)
		}
	case model.ProviderNodeStatusReview, model.ProviderNodeStatusActive:
		updateProviderNodeOnline(node)
	}
}

// updateProviderNodeOnline applies hysteresis to probe results and, for
// active nodes, drives the channel: offline -> automatically disabled, back
// online -> enabled. A channel an administrator disabled by hand stays off.
func updateProviderNodeOnline(node *model.ProviderNode) {
	online := node.Online
	if node.ProbeFailures >= providerFailuresToOffline {
		online = false
	} else if node.ProbeSuccesses >= providerSuccessesToOnline {
		online = true
	}
	if node.Status == model.ProviderNodeStatusActive && node.ChannelId != 0 && online && node.Online {
		// New API disables a channel on its own after failed requests even
		// while probes pass. Treat that as going offline, so the channel
		// comes back only after fresh consecutive good probes instead of on
		// the very next sweep.
		if status, err := model.GetProviderChannelStatus(node.ChannelId); err == nil && status == common.ChannelStatusAutoDisabled {
			online = false
		}
	}
	if online != node.Online {
		if err := model.SetProviderNodeOnline(node, online); err != nil {
			return
		}
	}
	if node.Status != model.ProviderNodeStatusActive || node.ChannelId == 0 {
		return
	}
	var err error
	if online {
		_, err = model.SetProviderChannelStatus(node.ChannelId, []int{common.ChannelStatusAutoDisabled}, common.ChannelStatusEnabled)
	} else {
		_, err = model.SetProviderChannelStatus(node.ChannelId, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled)
	}
	if err != nil {
		common.SysError(common.LogText("provider node %d: set channel status: %v", node.Id, err))
	}
}

func promoteProviderNode(ctx context.Context, node *model.ProviderNode) {
	setting := operation_setting.GetProviderSetting()
	baseURL := providerBaseURL(node.TailnetIp, node.EnginePort)
	tag := providerChannelTag
	priority := int64(0)
	weight := uint(1)
	remark := fmt.Sprintf("provider node %d, user %d", node.Id, node.UserId)
	channel := &model.Channel{
		Type:        constant.ChannelTypeOpenAI,
		Key:         node.EngineKey,
		Status:      common.ChannelStatusManuallyDisabled,
		Name:        ProviderChannelName(node.Id),
		Weight:      &weight,
		CreatedTime: common.GetTimestamp(),
		BaseURL:     &baseURL,
		Models:      node.Models,
		Group:       setting.ChannelGroup,
		Priority:    &priority,
		Tag:         &tag,
		Remark:      &remark,
	}
	if override := providerParamOverride(strings.Split(node.Models, ",")); override != "" {
		channel.ParamOverride = &override
	}
	// The channel reaches the node the same way the probes do.
	channel.SetSetting(dto.ChannelSettings{Proxy: operation_setting.GetHeadscaleConfig().TailnetProxy})
	if err := model.PromoteProviderNodeToReview(node, channel); err != nil {
		logger.LogWarn(ctx, common.LogText("provider node %d: create channel: %v", node.Id, err))
		return
	}
	node.Status, node.ChannelId = model.ProviderNodeStatusReview, channel.Id
	updateProviderNodeOnline(node)
}

// ProviderChannelName names the channel of a provider node; settlement uses
// the prefix to skip the node lookup for every other channel.
func ProviderChannelName(nodeId int) string { return ProviderChannelNamePrefix + strconv.Itoa(nodeId) }

const ProviderChannelNamePrefix = "provider-"

// providerParamOverride builds the channel param_override for the catalog
// models a node serves. One distinct override is used as is; different
// overrides become operations that each apply only to their own model.
func providerParamOverride(models []string) string {
	overrides := map[string]string{}
	for _, name := range models {
		if entry, ok := operation_setting.FindProviderModel(name); ok && entry.ParamOverride != "" {
			overrides[name] = entry.ParamOverride
		}
	}
	distinct := map[string]bool{}
	for _, o := range overrides {
		distinct[o] = true
	}
	if len(distinct) == 0 {
		return ""
	}
	if len(distinct) == 1 && len(overrides) == len(models) {
		for o := range distinct {
			return o
		}
	}
	var operations []map[string]any
	for _, name := range models {
		raw, ok := overrides[name]
		if !ok {
			continue
		}
		var parsed map[string]any
		if err := common.UnmarshalJsonStr(raw, &parsed); err != nil {
			common.SysError(common.LogText("provider model %s: invalid param_override: %v", name, err))
			continue
		}
		condition := []map[string]any{{"path": "model", "mode": "full", "value": name}}
		if ops, ok := parsed["operations"].([]any); ok {
			for _, op := range ops {
				if opMap, ok := op.(map[string]any); ok {
					opMap["conditions"] = condition
					operations = append(operations, opMap)
				}
			}
			continue
		}
		keys := make([]string, 0, len(parsed))
		for key := range parsed {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			operations = append(operations, map[string]any{"path": key, "mode": "set", "value": parsed[key], "conditions": condition})
		}
	}
	data, err := common.Marshal(map[string]any{"operations": operations})
	if err != nil {
		return ""
	}
	return string(data)
}

// ---- probing ----

// providerProbe is one probe result. explicit marks an answer from the
// engine that it is not ready (which takes the node offline at once), as
// opposed to not reaching it at all.
type providerProbe struct {
	models   []string
	err      error
	explicit bool
}

// probeProviderEngine checks that the engine is ready and reads which catalog
// models it serves, using the node's key. An engine can list its models while
// weights are still loading, so /health must also report ready.
func probeProviderEngine(ctx context.Context, node *model.ProviderNode, ip string) providerProbe {
	base := providerBaseURL(ip, node.EnginePort)
	var health struct {
		Status *string `json:"status"`
	}
	if status, err := getProviderEngineJSON(ctx, base+"/health", node.EngineKey, &health); err != nil {
		return providerProbe{err: err, explicit: status != 0}
	}
	if health.Status != nil && *health.Status != "ok" {
		return providerProbe{err: fmt.Errorf("engine not ready: %s", clampProviderText(*health.Status, 64)), explicit: true}
	}
	var listed struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if status, err := getProviderEngineJSON(ctx, base+"/v1/models", node.EngineKey, &listed); err != nil {
		return providerProbe{err: err, explicit: status != 0}
	}
	var served []string
	for _, m := range listed.Data {
		if _, ok := operation_setting.FindProviderModel(m.Id); ok && !slices.Contains(served, m.Id) {
			served = append(served, m.Id)
		}
	}
	if len(served) == 0 {
		return providerProbe{err: errors.New("no catalog model served"), explicit: true}
	}
	slices.Sort(served)
	return providerProbe{models: served}
}

// getProviderEngineJSON GETs a JSON document from a node's engine and returns
// the HTTP status it answered with (0 when it could not be reached). A body
// that is not JSON is accepted for /health (out stays zero).
func getProviderEngineJSON(ctx context.Context, url, engineKey string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+engineKey)
	resp, err := providerProbeClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	path := req.URL.Path
	if resp.StatusCode != http.StatusOK {
		var reason struct {
			Status string `json:"status"`
		}
		if common.Unmarshal(data, &reason) == nil && reason.Status != "" {
			return resp.StatusCode, fmt.Errorf("engine not ready: %s", clampProviderText(reason.Status, 64))
		}
		return resp.StatusCode, fmt.Errorf("engine %s: HTTP %d", path, resp.StatusCode)
	}
	if len(bytes.TrimSpace(data)) == 0 && path == "/health" {
		return resp.StatusCode, nil
	}
	if err := common.Unmarshal(data, out); err != nil && path != "/health" {
		return resp.StatusCode, fmt.Errorf("engine %s: %w", path, err)
	}
	return resp.StatusCode, nil
}

func firstIPv4(addrs []string) string {
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a
		}
	}
	return ""
}
