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
	"net/http"
	"net/netip"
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
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"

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

var headscaleClient = &http.Client{
	Timeout:       10 * time.Second,
	Transport:     &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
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

var errHeadscaleMissing = errors.New("Headscale object no longer exists")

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
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("headscale %s %s: %w", method, path, errHeadscaleMissing)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("headscale %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return common.Unmarshal(data, out)
}

// CreateProviderAuthKey issues a single-use, short-lived, provider-tagged key.
func createProviderAuthKey(ctx context.Context, expires int64) (*headscalePreAuthKey, error) {
	var resp struct {
		PreAuthKey headscalePreAuthKey `json:"preAuthKey"`
	}
	err := headscaleDo(ctx, http.MethodPost, "/api/v1/preauthkey", map[string]any{
		"user":       operation_setting.GetHeadscaleConfig().User,
		"reusable":   false,
		"ephemeral":  false,
		"expiration": time.Unix(expires, 0).UTC().Format(time.RFC3339),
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
	var found headscaleNode
	for _, d := range devices {
		if d.preAuthKeyId() != keyId {
			continue
		}
		if found.Id != "" || !trustedProviderDevice(d) || d.Id == "" {
			return headscaleNode{}, false
		}
		found = d
	}
	return found, found.Id != ""
}

// ---- enrollment ----

type ProviderEndpoint = model.ProviderEndpoint

type ProviderEnrollRequest struct {
	Gpu          string `json:"gpu"`
	AgentVersion string `json:"agent_version"`
}

type ProviderBootstrap struct {
	LoginServer string `json:"login_server"`
	Hostname    string `json:"hostname"`
	AuthKey     string `json:"auth_key"`
}

type ProviderEnrollment struct {
	NodeId  int    `json:"node_id"`
	NodeKey string `json:"node_key"`

	Bootstrap ProviderBootstrap `json:"bootstrap"`
}

var (
	ErrProviderEnrollInvalid   = errors.New("invalid or expired enrollment token")
	ErrProviderEnrollUsed      = errors.New("enrollment token already used: the node has joined the tailnet")
	ErrProviderEndpointType    = errors.New("unsupported endpoint type")
	ErrProviderEndpointAddress = errors.New("invalid endpoint address or device ownership")
	ErrProviderUnavailable     = errors.New("provider network unavailable")
)

// CheckProviderEnrollToken verifies the credential without issuing network
// material, including when the request payload is malformed.
func CheckProviderEnrollToken(token string) (*model.ProviderNode, error) {
	now := time.Now().Unix()
	node, err := model.GetProviderNodeByTokenHash(HashProviderToken(token))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrProviderEnrollInvalid
	}
	if err != nil {
		return nil, err
	}
	if node.ContractVersion != 1 || node.Status == model.ProviderNodeStatusRevoked {
		return nil, ErrProviderEnrollInvalid
	}
	if node.HeadscaleNodeId != "" {
		return nil, ErrProviderEnrollUsed
	}
	if node.EnrollExpiresAt <= now {
		return nil, ErrProviderEnrollInvalid
	}
	return node, nil
}

func EnrollProviderNode(ctx context.Context, token string, req ProviderEnrollRequest) (*ProviderEnrollment, error) {
	providerWriter.Lock()
	defer providerWriter.Unlock()
	node, err := CheckProviderEnrollToken(token)
	if err != nil {
		return nil, err
	}
	if !ProviderNetworkReady() {
		return nil, ErrProviderUnavailable
	}
	now := time.Now().Unix()
	if node.IssuingUntil > now {
		return nil, errors.New("previous pre-auth key issuance is unresolved")
	}
	checkJoined := func() error {
		devices, err := listHeadscaleNodes(ctx)
		if err != nil {
			return err
		}
		for _, d := range devices {
			if d.preAuthKeyId() == node.HeadscaleKeyId {
				if trustedProviderDevice(d) && d.Id != "" {
					if err := model.SetProviderNodeTailnet(node, d.Id, providerDeviceIP(d.IpAddresses)); err != nil {
						return err
					}
				}
				return ErrProviderEnrollUsed
			}
		}
		return nil
	}
	if node.HeadscaleKeyId != "" {
		if err := checkJoined(); err != nil {
			return nil, err
		}
		if err := expireProviderAuthKey(ctx, node.HeadscaleKeyId); err != nil {
			return nil, err
		}
		// A device could have joined while its old key was expiring.
		if err := checkJoined(); err != nil {
			return nil, err
		}
	}
	nodeKey := node.EngineKey
	if nodeKey == "" {
		nodeKey, err = NewProviderSecret("")
		if err != nil {
			return nil, err
		}
	}
	now = time.Now().Unix()
	expires := now + int64(providerAuthKeyTTL/time.Second)
	if err := model.ReserveProviderAuthKey(node, now, expires); err != nil {
		return nil, err
	}
	key, err := createProviderAuthKey(ctx, expires)
	if err != nil {
		return nil, err
	}
	if err = model.RedeemProviderNode(node, time.Now().Unix(), key.Id, nodeKey, HashProviderToken(nodeKey), clampProviderText(req.Gpu, 255), clampProviderText(req.AgentVersion, 32)); err != nil {
		// The durable reservation remains until expiration even if this
		// request dies before Headscale processes the cancellation.
		_ = expireProviderAuthKey(ctx, key.Id)
		return nil, err
	}
	return &ProviderEnrollment{NodeId: node.Id, NodeKey: nodeKey, Bootstrap: ProviderBootstrap{
		LoginServer: operation_setting.GetHeadscaleConfig().LoginServer,
		Hostname:    ProviderNodeHostname(node.Id),
		AuthKey:     key.Key,
	}}, nil
}

var ErrProviderNodeLimit = errors.New("provider node limit reached")

func CreateProviderNode(node *model.ProviderNode) error {
	providerWriter.Lock()
	defer providerWriter.Unlock()
	if !ProviderNetworkReady() {
		return ErrProviderUnavailable
	}
	count, err := model.CountLiveProviderNodes(node.UserId, common.GetTimestamp())
	if err != nil {
		return err
	}
	if count >= int64(operation_setting.GetProviderSetting().MaxNodesPerUser) {
		return ErrProviderNodeLimit
	}
	return model.CreateProviderNode(node)
}

func ProviderNodeHostname(id int) string { return "dibu-node-" + strconv.Itoa(id) }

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
		if node.Online && EffectiveProviderEndpoint(node) != nil && node.ChannelId > 0 {
			if status, err := model.GetProviderChannelStatus(node.ChannelId); err == nil && status == common.ChannelStatusEnabled {
				return "online"
			}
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
	providerWriter.Lock()
	defer providerWriter.Unlock()
	node, err := model.GetProviderNode(node.Id)
	if err != nil {
		return err
	}
	// Remote IDs belong to one Headscale instance. A completed removal must
	// remain local even if the control plane has since been replaced.
	if node.Status == model.ProviderNodeStatusRevoked && !node.CleanupPending {
		return nil
	}
	if err := ensureProviderWriter(); err != nil {
		return err
	}
	ProviderEgressClose(node.Id)
	if node.Status != model.ProviderNodeStatusRevoked {
		if err := model.RevokeProviderNode(node); err != nil {
			return err
		}
	}
	if operation_setting.GetHeadscaleConfig().URL == "" {
		if node.HeadscaleKeyId != "" || node.EffectiveEndpoint != "" {
			return ErrProviderUnavailable
		}
		return nil
	}
	if err := writeProviderPolicy(ctx, nil); err != nil {
		closeProviderNetwork()
		return err
	}
	if err := cleanupRevokedProvider(ctx, node); err != nil {
		logger.LogWarn(ctx, common.LogText("provider node %d: network cleanup pending: %v", node.Id, err))
		return err
	}
	return nil
}

func cleanupRevokedProvider(ctx context.Context, node *model.ProviderNode) error {
	if node.HeadscaleKeyId != "" {
		err := expireProviderAuthKey(ctx, node.HeadscaleKeyId)
		if err != nil && !errors.Is(err, errHeadscaleMissing) {
			return err
		}
	}
	if node.HeadscaleKeyId != "" || node.HeadscaleNodeId != "" {
		devices, err := listHeadscaleNodes(ctx)
		if err != nil {
			return err
		}
		for _, d := range devices {
			matchesKey := node.HeadscaleKeyId != "" && d.preAuthKeyId() == node.HeadscaleKeyId
			matchesDevice := node.HeadscaleNodeId != "" && d.Id == node.HeadscaleNodeId
			if !matchesKey && !matchesDevice {
				continue
			}
			if !matchesKey || !trustedProviderDevice(d) {
				return errors.New("cannot verify ownership of remaining Headscale device")
			}
			if err := deleteHeadscaleNode(ctx, d.Id); err != nil && !errors.Is(err, errHeadscaleMissing) {
				return err
			}
		}
	}
	// An uncertain issuance has no remote key ID; its absolute validity
	// deadline was recorded before the create, and it can never gain a grant.
	if node.IssuingUntil > common.GetTimestamp() {
		return errors.New("waiting for uncertain pre-auth key to expire")
	}
	return model.CompleteRevokedProviderCleanup(node.Id)
}

func retryProviderCleanup(ctx context.Context) {
	var rows []*model.ProviderNode
	if err := model.DB.Where("status = ? AND cleanup_pending = ?", model.ProviderNodeStatusRevoked, true).Order("id").Find(&rows).Error; err != nil {
		return
	}
	for _, node := range rows {
		if err := cleanupRevokedProvider(ctx, node); err != nil {
			logger.LogWarn(ctx, common.LogText("provider node %d: network cleanup pending: %v", node.Id, err))
		}
	}
}

func ApproveProviderNode(id int) error {
	providerWriter.Lock()
	defer providerWriter.Unlock()
	node, err := model.GetProviderNode(id)
	if err != nil {
		return err
	}
	if !ProviderNetworkReady() || EffectiveProviderEndpoint(node) == nil || !node.Online || node.Models == "" {
		return model.ErrProviderNodeStateChanged
	}
	return model.ApproveProviderNode(id)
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
		providerWriter.Lock()
		if err := retireLegacyProviders(); err != nil {
			common.SysError(common.LogText("provider legacy retirement: %v", err))
		}
		providerWriter.Unlock()
		gopool.Go(func() {
			ticker := time.NewTicker(providerSweepInterval)
			defer ticker.Stop()
			for {
				SweepProviderNodes(context.Background())
				<-ticker.C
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

	providerWriter.Lock()
	if err := prepareProviderPolicy(ctx); err != nil {
		providerWriter.Unlock()
		if operation_setting.ProviderNetworkReady() {
			logger.LogWarn(ctx, common.LogText("provider reconciliation: %v", err))
		}
		return
	}
	devices, err := listHeadscaleNodes(ctx)
	if err != nil {
		closeProviderNetwork()
		providerWriter.Unlock()
		return
	}
	nodes, err := model.ListSweepProviderNodes()
	if err != nil {
		closeProviderNetwork()
		providerWriter.Unlock()
		return
	}
	retryProviderCleanup(ctx)
	keys := map[string]bool{}
	for _, node := range nodes {
		if node.HeadscaleKeyId != "" {
			keys[node.HeadscaleKeyId] = true
		}
	}
	for _, d := range devices {
		if trustedProviderDevice(d) && d.preAuthKeyId() != "" && !keys[d.preAuthKeyId()] {
			_ = deleteHeadscaleNode(ctx, d.Id)
		}
	}
	verified := map[int]int64{}
	changed := false
	for _, node := range nodes {
		if e := EffectiveProviderEndpoint(node); e != nil {
			addr, err := canonicalProviderEndpoint(*e)
			if err == nil {
				_, err = providerOwnerInInventory(devices, node, addr.Addr())
			}
			if err == nil {
				verified[node.Id] = node.EndpointGeneration
			} else {
				ProviderEgressClose(node.Id)
				if err := model.StageProviderEndpoint(node, node.DesiredEndpoint); err != nil {
					closeProviderNetwork()
					providerWriter.Unlock()
					return
				}
				changed = true
			}
		}
		d, matched := findProviderDevice(devices, node.HeadscaleKeyId)
		if matched && (node.HeadscaleNodeId == "" || node.HeadscaleNodeId == d.Id) && (node.HeadscaleNodeId != d.Id || !slices.Contains(d.IpAddresses, node.TailnetIp)) {
			_ = model.SetProviderNodeTailnet(node, d.Id, providerDeviceIP(d.IpAddresses))
		}
	}
	if changed {
		if err := writeProviderPolicy(ctx, nil); err != nil {
			closeProviderNetwork()
			providerWriter.Unlock()
			return
		}
	}
	providerWriter.Unlock()

	sem := make(chan struct{}, providerProbeConcurrency)
	var wg sync.WaitGroup
	for _, node := range nodes {
		sem <- struct{}{}
		wg.Go(func() { defer func() { <-sem }(); sweepProviderNode(ctx, node.Id, verified[node.Id]) })
	}
	wg.Wait()
}

func sweepProviderNode(ctx context.Context, id int, verifiedGeneration int64) {
	providerWriter.Lock()
	node, err := model.GetProviderNode(id)
	if err != nil || node.Status == model.ProviderNodeStatusRevoked || node.DesiredEndpoint == "" || !ProviderNetworkReady() {
		providerWriter.Unlock()
		return
	}
	if verifiedGeneration == 0 || verifiedGeneration != node.EndpointGeneration || EffectiveProviderEndpoint(node) == nil {
		_, err = publishProviderEndpoint(ctx, node, ProviderEndpoint{Type: ProviderEndpointTailscale, URL: node.DesiredEndpoint}, true)
		if err != nil {
			providerWriter.Unlock()
			return
		}
		node, err = model.GetProviderNode(id)
	}
	providerWriter.Unlock()
	if err != nil {
		return
	}
	probe := probeProviderEngine(ctx, node)
	providerWriter.Lock()
	defer providerWriter.Unlock()
	current, err := model.GetProviderNode(id)
	if err != nil {
		closeProviderNetwork()
		return
	}
	if !ProviderNetworkReady() || current.EndpointGeneration != node.EndpointGeneration || EffectiveProviderEndpoint(current) == nil {
		return
	}
	node = current
	now := common.GetTimestamp()
	errText := ""
	if probe.err != nil {
		errText = probe.err.Error()
	}
	if err := model.RecordProviderNodeProbe(node, probe.err == nil, probe.explicit, errText, providerFailuresToOffline, now); err != nil {
		withdrawFailedProbe(ctx, node, err)
		return
	}
	if probe.models != nil && strings.Join(probe.models, ",") != node.Models {
		if err := model.SetProviderNodeModels(node, probe.models, providerParamOverride(probe.models)); err != nil {
			withdrawFailedProbe(ctx, node, err)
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
		if err := updateProviderNodeOnline(node); err != nil {
			withdrawFailedProbe(ctx, node, err)
		}
	}
}

// A new health or model observation supersedes the old one even when the
// database fails to save it. Retract this generation and require a fresh proof.
func withdrawFailedProbe(ctx context.Context, node *model.ProviderNode, cause error) {
	logger.LogWarn(ctx, common.LogText("provider node %d: probe persistence failed: %v", node.Id, cause))
	ProviderEgressClose(node.Id)
	if err := model.StageProviderEndpoint(node, node.DesiredEndpoint); err != nil {
		closeProviderNetwork()
		return
	}
	if err := writeProviderPolicy(ctx, nil); err != nil {
		closeProviderNetwork()
	}
}

// updateProviderNodeOnline applies hysteresis to probe results and, for
// active nodes, drives the channel: offline -> automatically disabled, back
// online -> enabled. A channel an administrator disabled by hand stays off.
func updateProviderNodeOnline(node *model.ProviderNode) error {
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
		status, err := model.GetProviderChannelStatus(node.ChannelId)
		if err != nil {
			return err
		}
		if status == common.ChannelStatusAutoDisabled {
			online = false
		}
	}
	if online != node.Online {
		if err := model.SetProviderNodeOnline(node, online); err != nil {
			return err
		}
	}
	if node.Status != model.ProviderNodeStatusActive || node.ChannelId == 0 {
		return nil
	}
	var err error
	if online {
		_, err = model.SetProviderChannelStatus(node.ChannelId, []int{common.ChannelStatusAutoDisabled}, common.ChannelStatusEnabled)
	} else {
		_, err = model.SetProviderChannelStatus(node.ChannelId, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled)
	}
	return err
}

func promoteProviderNode(ctx context.Context, node *model.ProviderNode) {
	setting := operation_setting.GetProviderSetting()
	baseURL := node.EffectiveEndpoint
	tag := providerChannelTag
	priority := int64(0)
	weight := uint(1)
	remark := fmt.Sprintf("provider node %d, user %d", node.Id, node.UserId)
	channel := &model.Channel{
		ProviderNodeID: node.Id,
		Type:           constant.ChannelTypeOpenAI,
		Key:            node.EngineKey,
		Status:         common.ChannelStatusManuallyDisabled,
		Name:           ProviderChannelName(node.Id),
		Weight:         &weight,
		CreatedTime:    common.GetTimestamp(),
		BaseURL:        &baseURL,
		Models:         node.Models,
		Group:          setting.ChannelGroup,
		Priority:       &priority,
		Tag:            &tag,
		Remark:         &remark,
	}
	if override := providerParamOverride(strings.Split(node.Models, ",")); override != "" {
		channel.ParamOverride = &override
	}
	if err := model.PromoteProviderNodeToReview(node, channel); err != nil {
		logger.LogWarn(ctx, common.LogText("provider node %d: create channel: %v", node.Id, err))
		return
	}
	node.Status, node.ChannelId = model.ProviderNodeStatusReview, channel.Id
	_ = model.SetProviderNodeOnline(node, true)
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
func probeProviderEngine(ctx context.Context, node *model.ProviderNode) providerProbe {
	base := node.EffectiveEndpoint
	client, err := providerProbeHTTPClient(node.Id, node.EndpointGeneration, base)
	if err != nil {
		return providerProbe{err: err, explicit: true}
	}
	var health struct {
		Status *string `json:"status"`
	}
	if status, err := getProviderEngineJSON(ctx, client, base+"/health", node.EngineKey, &health); err != nil {
		return providerProbe{err: err, explicit: status != 0}
	}
	if health.Status == nil {
		return providerProbe{err: errors.New("missing engine health status"), explicit: true}
	}
	if *health.Status != "ok" {
		return providerProbe{err: fmt.Errorf("engine not ready: %s", clampProviderText(*health.Status, 64)), explicit: true}
	}
	var listed struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if status, err := getProviderEngineJSON(ctx, client, base+"/v1/models", node.EngineKey, &listed); err != nil {
		return providerProbe{err: err, explicit: status != 0}
	}
	var served []string
	for _, m := range listed.Data {
		if _, ok := operation_setting.FindProviderModel(m.Id); ok && !slices.Contains(served, m.Id) {
			served = append(served, m.Id)
		}
	}
	if len(served) == 0 {
		return providerProbe{models: []string{}, err: errors.New("no catalog model served"), explicit: true}
	}
	slices.Sort(served)
	return providerProbe{models: served}
}

// getProviderEngineJSON GETs a JSON document from a node's engine and returns
// the HTTP status it answered with (0 when it could not be reached).
func getProviderEngineJSON(ctx context.Context, client *http.Client, url, engineKey string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+engineKey)
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return resp.StatusCode, errors.New("invalid engine response body")
	}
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

	if err := common.Unmarshal(data, out); err != nil {
		return resp.StatusCode, fmt.Errorf("engine %s: %w", path, err)
	}
	return resp.StatusCode, nil
}

func providerDeviceIP(addrs []string) string {
	var v6 string
	for _, raw := range addrs {
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" {
			continue
		}
		if providerTailV4.Contains(ip) {
			return ip.String()
		}
		if v6 == "" && providerTailV6.Contains(ip) {
			v6 = ip.String()
		}
	}
	return v6
}
