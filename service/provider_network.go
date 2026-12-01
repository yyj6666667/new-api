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
// platform's Headscale tailnet. The deployer on the node picks a catalog
// model, serves it, and enrolls once. The gateway owns every fact it routes
// on: it matches the Headscale device to the pre-auth key it issued, probes
// the engine itself over the tailnet, and drives the node's New API channel
// from those probes.

const (
	ProviderTag               = "tag:dibu-provider"
	providerSweepInterval     = 15 * time.Second
	providerProbeTimeout      = 4 * time.Second
	providerFailuresToOffline = 3
	providerSuccessesToOnline = 2
	providerAuthKeyTTL        = 15 * time.Minute
	providerProbeConcurrency  = 16
)

var headscaleClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

// providerProbeClient reaches node engines: through the configured tailnet
// proxy, or directly when the gateway host routes the tailnet itself. Never
// through an ambient proxy from the environment. Probes are infrequent, so
// connections are not kept alive and a client per probe holds nothing open.
func providerProbeClient() *http.Client {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	if proxy := operation_setting.GetHeadscaleConfig().TailnetProxy; proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: providerProbeTimeout, Transport: transport}
}

// ---- tokens ----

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

// ---- enrollment ----

// ProviderEngineProfile is what the deployer's engine must serve: the model
// under this exact name, on this port, accepting this bearer key.
type ProviderEngineProfile struct {
	Model string `json:"model"`
	Port  int    `json:"port"`
	Key   string `json:"key"`
}

type ProviderEnrollment struct {
	NodeId      int                   `json:"node_id"`
	Hostname    string                `json:"hostname"`
	LoginServer string                `json:"login_server"`
	AuthKey     string                `json:"auth_key"`
	Engine      ProviderEngineProfile `json:"engine"`
}

type ProviderEnrollRequest struct {
	Token        string `json:"token"`
	Model        string `json:"model"`
	Port         int    `json:"port"`
	Gpu          string `json:"gpu"`
	AgentVersion string `json:"agent_version"`
}

var (
	ErrProviderEnrollInvalid = errors.New("invalid or expired enrollment token")
	ErrProviderEnrollModel   = errors.New("model is not in the platform catalog")
	ErrProviderEnrollPort    = errors.New("port is outside the allowed engine port range")
)

// EnrollProviderNode redeems a one-time enrollment token. The declared model
// and port are checked before the token is touched, so a deployer can fix
// them and retry. The Headscale key is issued before the token is consumed;
// if redemption then loses a race, the key is expired again so it can never
// join.
func EnrollProviderNode(ctx context.Context, req ProviderEnrollRequest) (*ProviderEnrollment, error) {
	setting := operation_setting.GetProviderSetting()
	if _, ok := operation_setting.FindProviderModel(req.Model); !ok {
		return nil, ErrProviderEnrollModel
	}
	if req.Port < setting.EnginePortMin || req.Port > setting.EnginePortMax {
		return nil, ErrProviderEnrollPort
	}
	now := common.GetTimestamp()
	node, err := model.GetPendingProviderNodeByToken(HashProviderToken(req.Token), now)
	if err != nil {
		return nil, ErrProviderEnrollInvalid
	}
	key, err := CreateProviderAuthKey(ctx)
	if err != nil {
		return nil, err
	}
	engineKey, err := NewProviderSecret("")
	if err != nil {
		return nil, err
	}
	if err := model.RedeemProviderNode(node.Id, now, key.Id, engineKey, req.Model, req.Port,
		clampProviderText(req.Gpu, 255), clampProviderText(req.AgentVersion, 32)); err != nil {
		if expErr := expireProviderAuthKey(ctx, key.Id); expErr != nil {
			common.SysError(common.LogText("provider node %d: failed to expire unused pre-auth key: %v", node.Id, expErr))
		}
		if errors.Is(err, model.ErrProviderNodeStateChanged) {
			return nil, ErrProviderEnrollInvalid
		}
		return nil, err
	}
	return &ProviderEnrollment{
		NodeId:      node.Id,
		Hostname:    ProviderNodeHostname(node.Id),
		LoginServer: operation_setting.GetHeadscaleConfig().LoginServer,
		AuthKey:     key.Key,
		Engine:      ProviderEngineProfile{Model: req.Model, Port: req.Port, Key: engineKey},
	}, nil
}

func ProviderNodeHostname(id int) string { return "dibu-node-" + strconv.Itoa(id) }

// clampProviderText bounds agent-supplied display text to a column width
// without leaving a split UTF-8 sequence.
func clampProviderText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// ---- approval and revocation ----

// ApproveProviderNode makes a reviewed node serve traffic. The channel is
// enabled right away when the last probe succeeded; otherwise it is marked
// automatically disabled and the sweeper enables it on recovery.
func ApproveProviderNode(id int) error {
	if err := model.ApproveProviderNode(id); err != nil {
		return err
	}
	node, err := model.GetProviderNode(id)
	if err != nil {
		return err
	}
	status := common.ChannelStatusAutoDisabled
	if node.Online {
		status = common.ChannelStatusEnabled
	}
	_, err = model.SetProviderChannelStatus(node.ChannelId, []int{common.ChannelStatusManuallyDisabled}, status)
	return err
}

// RevokeProviderNode stops a node for good: its channel is disabled by hand
// (so automatic recovery never re-enables it) and its tailnet device deleted.
func RevokeProviderNode(ctx context.Context, node *model.ProviderNode) error {
	if err := model.RevokeProviderNode(node.Id); err != nil {
		return err
	}
	if node.ChannelId > 0 {
		if _, err := model.SetProviderChannelStatus(node.ChannelId,
			[]int{common.ChannelStatusEnabled, common.ChannelStatusAutoDisabled}, common.ChannelStatusManuallyDisabled); err != nil {
			return err
		}
	}
	if node.HeadscaleKeyId != "" {
		_ = expireProviderAuthKey(ctx, node.HeadscaleKeyId)
	}
	if node.HeadscaleNodeId != "" {
		if err := deleteHeadscaleNode(ctx, node.HeadscaleNodeId); err != nil {
			// The sweeper retries revoked nodes that still hold a device id.
			common.SysError(common.LogText("provider node %d: delete headscale device: %v", node.Id, err))
			return nil
		}
		_ = model.ClearProviderNodeHeadscale(node.Id)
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

// SweepProviderNodes runs one pass: match devices, probe engines, move nodes
// to review, and switch channels of active nodes on/off from probe results.
func SweepProviderNodes(ctx context.Context) {
	if !providerSweepRunning.CompareAndSwap(false, true) {
		return
	}
	defer providerSweepRunning.Store(false)

	nodes, err := model.ListSweepProviderNodes()
	if err != nil || len(nodes) == 0 {
		return
	}
	devices, err := listHeadscaleNodes(ctx)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("provider sweep: list headscale nodes: %v", err))
		return
	}
	byKey := make(map[string]headscaleNode, len(devices))
	byId := make(map[string]headscaleNode, len(devices))
	for _, d := range devices {
		byId[d.Id] = d
		if d.PreAuthKey != nil && d.PreAuthKey.Id != "" {
			byKey[d.PreAuthKey.Id] = d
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
			sweepProviderNode(ctx, node, byKey, byId)
		})
	}
	wg.Wait()
}

func sweepProviderNode(ctx context.Context, node *model.ProviderNode, byKey, byId map[string]headscaleNode) {
	if node.Status == model.ProviderNodeStatusRevoked {
		if _, exists := byId[node.HeadscaleNodeId]; exists {
			if err := deleteHeadscaleNode(ctx, node.HeadscaleNodeId); err != nil {
				return
			}
		}
		_ = model.ClearProviderNodeHeadscale(node.Id)
		return
	}

	// Match the device to the key this gateway issued; never trust a claimed IP.
	device, ok := byKey[node.HeadscaleKeyId]
	if ok && !slices.Contains(device.Tags, ProviderTag) {
		ok = false
	}
	ip := ""
	if ok {
		ip = firstIPv4(device.IpAddresses)
		if device.Id != node.HeadscaleNodeId || ip != node.TailnetIp {
			if err := model.SetProviderNodeTailnet(node.Id, device.Id, ip); err != nil {
				return
			}
			node.HeadscaleNodeId, node.TailnetIp = device.Id, ip
		}
	}

	now := common.GetTimestamp()
	probeErr := errors.New("node has not joined the tailnet")
	if ip != "" {
		probeErr = probeProviderEngine(ctx, node, ip)
	}
	errText := ""
	if probeErr != nil {
		errText = probeErr.Error()
	}
	if err := model.RecordProviderNodeProbe(node, probeErr == nil, errText, now); err != nil {
		return
	}

	switch node.Status {
	case model.ProviderNodeStatusEnrolled:
		if probeErr == nil {
			promoteProviderNode(ctx, node)
		}
	case model.ProviderNodeStatusReview, model.ProviderNodeStatusActive:
		updateProviderNodeOnline(node)
	}
}

// updateProviderNodeOnline applies hysteresis to probe results. For active
// nodes it also drives the channel: offline -> automatically disabled, back
// online -> enabled. A channel an administrator disabled by hand stays off.
func updateProviderNodeOnline(node *model.ProviderNode) {
	online := node.Online
	if node.ProbeFailures >= providerFailuresToOffline {
		online = false
	} else if node.ProbeSuccesses >= providerSuccessesToOnline {
		online = true
	}
	if online != node.Online {
		if err := model.SetProviderNodeOnline(node.Id, online); err != nil {
			return
		}
		node.Online = online
	}
	if node.Status != model.ProviderNodeStatusActive || node.ChannelId == 0 {
		return
	}
	// Only enabled <-> automatically disabled; a manual disable stays.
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
	baseURL := "http://" + net.JoinHostPort(node.TailnetIp, strconv.Itoa(node.EnginePort))
	tag := "dibu-provider"
	priority := int64(0)
	weight := uint(1)
	remark := fmt.Sprintf("provider node %d, user %d", node.Id, node.UserId)
	channel := &model.Channel{
		Type:        constant.ChannelTypeOpenAI,
		Key:         node.EngineKey,
		Status:      common.ChannelStatusManuallyDisabled,
		Name:        fmt.Sprintf("provider-%d", node.Id),
		Weight:      &weight,
		CreatedTime: common.GetTimestamp(),
		BaseURL:     &baseURL,
		Models:      node.Model,
		Group:       setting.ChannelGroup,
		Priority:    &priority,
		Tag:         &tag,
		Remark:      &remark,
	}
	if entry, ok := operation_setting.FindProviderModel(node.Model); ok && entry.ParamOverride != "" {
		override := entry.ParamOverride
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

// probeProviderEngine checks that the engine is ready and serving the model
// the node declared, with the key issued to it. An engine can list its model
// while weights are still loading, so /health must also report ready.
func probeProviderEngine(ctx context.Context, node *model.ProviderNode, ip string) error {
	base := "http://" + net.JoinHostPort(ip, strconv.Itoa(node.EnginePort))
	engineKey := node.EngineKey
	var health struct {
		Status string `json:"status"`
	}
	if err := getProviderEngineJSON(ctx, base+"/health", engineKey, &health); err != nil {
		return err
	}
	if health.Status != "" && !slices.Contains([]string{"ok", "healthy", "ready"}, strings.ToLower(health.Status)) {
		return fmt.Errorf("engine not ready: %s", health.Status)
	}
	var models struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if err := getProviderEngineJSON(ctx, base+"/v1/models", engineKey, &models); err != nil {
		return err
	}
	for _, m := range models.Data {
		if m.Id == node.Model {
			return nil
		}
	}
	return fmt.Errorf("engine does not serve %s", node.Model)
}

// getProviderEngineJSON GETs a JSON document from a node's engine. A body
// that is not JSON is accepted for /health (out stays zero).
func getProviderEngineJSON(ctx context.Context, url, engineKey string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+engineKey)
	resp, err := providerProbeClient().Do(req)
	if err != nil {
		return fmt.Errorf("engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	path := req.URL.Path
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("engine %s: HTTP %d", path, resp.StatusCode)
	}
	if err := common.Unmarshal(data, out); err != nil && path != "/health" {
		return fmt.Errorf("engine %s: %w", path, err)
	}
	return nil
}

func firstIPv4(addrs []string) string {
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a
		}
	}
	return ""
}
