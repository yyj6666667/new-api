package service

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// The deployment has one gateway process and one dedicated Headscale policy.
// All policy, endpoint and node lifecycle writers use this mutex. Probes run
// outside it and may only publish results for their original generation.
var providerWriter sync.Mutex
var policyReady atomic.Bool

func closeProviderNetwork() {
	policyReady.Store(false)
	ProviderEgressCloseAll()
}

var legacyProviderRetired bool // guarded by providerWriter
var providerStopped bool       // last confirmed disabled policy; guarded by providerWriter
var providerLock *os.File      // accessed under providerWriter

func ensureProviderWriter() error {
	if !common.IsMasterNode {
		return ErrProviderUnavailable
	}
	if providerLock != nil {
		return nil
	}
	path := os.Getenv("DIBU_PROVIDER_LOCK_FILE")
	if path == "" {
		return ErrProviderUnavailable
	}
	f, err := acquireProviderLock(path)
	if err != nil {
		return err
	}
	providerLock = f
	return nil
}

var gatewaySources []string // exact tailnet IPs of this coordinator; guarded by providerWriter
var providerSelf = ProviderGatewayIdentity

func gatewayIdentity(ctx context.Context, devices []headscaleNode) ([]string, error) {
	id, ips, err := providerSelf(ctx)
	if err != nil {
		return nil, err
	}
	local := make([]string, 0, len(ips))
	for _, ip := range ips {
		if !ip.IsValid() || (!providerTailV4.Contains(ip) && !providerTailV6.Contains(ip)) {
			return nil, ErrProviderUnavailable
		}
		local = append(local, ip.String())
	}
	slices.Sort(local)
	if len(local) == 0 || id == "" {
		return nil, ErrProviderUnavailable
	}
	found := false
	for _, d := range devices {
		if !slices.Contains(d.Tags, "tag:dibu-gateway") {
			continue
		}
		if found || len(d.Tags) != 1 || d.Id != id {
			return nil, ErrProviderUnavailable
		}
		remote := make([]string, 0, len(d.IpAddresses))
		for _, raw := range d.IpAddresses {
			ip, err := netip.ParseAddr(raw)
			if err != nil {
				return nil, err
			}
			remote = append(remote, ip.String())
		}
		slices.Sort(remote)
		if !slices.Equal(remote, local) {
			return nil, ErrProviderUnavailable
		}
		found = true
	}
	if !found {
		return nil, ErrProviderUnavailable
	}
	return local, nil
}

var providerProve = ProviderEndpointProof
var providerProbeHTTPClient = ProviderProbeHTTPClient

func providerConfigured() bool {
	return common.IsMasterNode && common.RetryTimes == 0 && operation_setting.ProviderNetworkReady() &&
		model.ProviderBillingReady() && ProviderTransportReady()
}

func ProviderNetworkReady() bool { return policyReady.Load() && providerConfigured() }

func EffectiveProviderEndpoint(node *model.ProviderNode) *ProviderEndpoint {
	if node.Status == model.ProviderNodeStatusRevoked || node.EffectiveEndpoint == "" || !ProviderNetworkReady() || !ProviderEgressMatches(node.Id, node.HeadscaleNodeId, node.EndpointGeneration, node.EffectiveEndpoint) {
		return nil
	}
	return &ProviderEndpoint{Type: ProviderEndpointTailscale, URL: node.EffectiveEndpoint}
}

func canonicalProviderEndpoint(e ProviderEndpoint) (netip.AddrPort, error) {
	if e.Type != ProviderEndpointTailscale {
		return netip.AddrPort{}, ErrProviderEndpointType
	}
	if strings.ContainsAny(e.URL, "?#%") || len(e.URL) > 256 {
		return netip.AddrPort{}, ErrProviderEndpointAddress
	}
	a, err := providerEndpointAddress(strings.TrimSuffix(e.URL, "/"))
	if err != nil || a.Addr().String() == "100.100.100.100" || a.Addr().String() == "fd7a:115c:a1e0::53" {
		return netip.AddrPort{}, ErrProviderEndpointAddress
	}
	return a, nil
}

func trustedProviderDevice(d headscaleNode) bool { return len(d.Tags) == 1 && d.Tags[0] == ProviderTag }

func verifyProviderOwner(ctx context.Context, node *model.ProviderNode, ip netip.Addr) (headscaleNode, error) {
	devices, err := listHeadscaleNodes(ctx)
	if err != nil {
		return headscaleNode{}, err
	}
	sources, err := gatewayIdentity(ctx, devices)
	if err != nil || !slices.Equal(sources, gatewaySources) {
		closeProviderNetwork()
		_ = writeProviderPolicy(ctx, nil)
		return headscaleNode{}, ErrProviderUnavailable
	}
	return providerOwnerInInventory(devices, node, ip)
}

func providerOwnerInInventory(devices []headscaleNode, node *model.ProviderNode, ip netip.Addr) (headscaleNode, error) {
	d, ok := findProviderDevice(devices, node.HeadscaleKeyId)
	if !ok || (node.HeadscaleNodeId != "" && node.HeadscaleNodeId != d.Id) {
		return headscaleNode{}, ErrProviderEndpointAddress
	}
	owner := false
	for _, peer := range devices {
		for _, raw := range peer.IpAddresses {
			peerIP, err := netip.ParseAddr(raw)
			if err != nil || peerIP != ip {
				continue
			}
			if peer.Id != d.Id {
				return headscaleNode{}, ErrProviderEndpointAddress
			}
			owner = true
		}
	}
	if !owner {
		return headscaleNode{}, ErrProviderEndpointAddress
	}
	return d, nil
}

type providerPolicyOwners struct {
	Gateway  []string `json:"tag:dibu-gateway"`
	Provider []string `json:"tag:dibu-provider"`
}

type providerPolicyRule struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Proto  string   `json:"proto"`
	Dst    []string `json:"dst"`
}

type providerPolicyRPC struct {
	Policy    string `json:"policy"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

func desiredProviderPolicy(extra *model.ProviderNode) (string, error) {
	nodes, err := model.ListSweepProviderNodes()
	if err != nil {
		return "", err
	}
	dst := []string{}
	for _, node := range nodes {
		endpoint := node.EffectiveEndpoint
		if extra != nil && extra.Id == node.Id {
			endpoint = extra.DesiredEndpoint
		} else if !ProviderEgressMatches(node.Id, node.HeadscaleNodeId, node.EndpointGeneration, endpoint) {
			continue
		}
		if endpoint == "" {
			continue
		}
		a, err := canonicalProviderEndpoint(ProviderEndpoint{Type: ProviderEndpointTailscale, URL: endpoint})
		if err != nil {
			return "", err
		}
		dst = append(dst, a.String())
	}
	slices.Sort(dst)
	rules := []providerPolicyRule{}
	if len(dst) > 0 {
		if len(gatewaySources) == 0 {
			return "", ErrProviderUnavailable
		}
		rules = append(rules, providerPolicyRule{Action: "accept", Src: gatewaySources, Proto: "tcp", Dst: slices.Compact(dst)})
	}
	data, err := common.Marshal(struct {
		TagOwners providerPolicyOwners `json:"tagOwners"`
		ACLs      []providerPolicyRule `json:"acls"`
	}{providerPolicyOwners{Gateway: []string{"dibu-ops@"}, Provider: []string{"dibu-ops@"}}, rules})
	return string(data), err
}

func checkProviderPolicy(ctx context.Context, expected string) error {
	var got providerPolicyRPC
	if err := headscaleDo(ctx, http.MethodGet, "/api/v1/policy", nil, &got); err != nil {
		return err
	}
	if got.Policy != expected || got.UpdatedAt == "" {
		return errors.New("Headscale policy readback differs from the gateway policy")
	}
	return nil
}

func writeProviderPolicy(ctx context.Context, extra *model.ProviderNode) error {
	raw, err := desiredProviderPolicy(extra)
	if err != nil {
		return err
	}
	req := providerPolicyRPC{Policy: raw}
	if err := headscaleDo(ctx, http.MethodPost, "/api/v1/policy/check", req, nil); err != nil {
		return err
	}
	if err := headscaleDo(ctx, http.MethodPut, "/api/v1/policy", req, nil); err != nil {
		return err
	}
	return checkProviderPolicy(ctx, raw)
}

// A cold start, configuration failure or policy drift closes persisted grants.
// Each endpoint is then proved again by the ordinary publication path.
func retireLegacyProviders() error {
	if legacyProviderRetired {
		return nil
	}
	if err := model.RetireLegacyProviderNodes(); err != nil {
		return err
	}
	legacyProviderRetired = true
	return nil
}

func prepareProviderPolicy(ctx context.Context) error {
	if !common.IsMasterNode {
		return ErrProviderUnavailable
	}
	if err := retireLegacyProviders(); err != nil {
		return err
	}
	if err := ensureProviderWriter(); err != nil {
		return err
	}
	if !model.ProviderBillingReady() {
		if err := model.RecoverProviderRelayReservations(); err != nil {
			return err
		}
	}
	configured := providerConfigured()
	cfg := operation_setting.GetHeadscaleConfig()
	if cfg.URL == "" || cfg.APIKey == "" {
		closeProviderNetwork()
		return ErrProviderUnavailable
	}
	if configured {
		devices, err := listHeadscaleNodes(ctx)
		if err == nil {
			gatewaySources, err = gatewayIdentity(ctx, devices)
		}
		if err != nil {
			configured = false
			gatewaySources = nil
		}
	}
	if !configured && providerStopped && !policyReady.Load() {
		expected, err := desiredProviderPolicy(nil)
		if err == nil && checkProviderPolicy(ctx, expected) == nil {
			retryProviderCleanup(ctx)
			return ErrProviderUnavailable
		}
	}
	if configured && policyReady.Load() {
		raw, err := desiredProviderPolicy(nil)
		if err == nil && checkProviderPolicy(ctx, raw) == nil {
			return nil
		}
	}
	closeProviderNetwork()
	var nodes []*model.ProviderNode
	if err := model.DB.Where("status <> ?", model.ProviderNodeStatusRevoked).Order("id").Find(&nodes).Error; err != nil {
		return err
	}
	for _, node := range nodes {
		ProviderEgressClose(node.Id)
		if node.EffectiveEndpoint != "" || node.Online || node.Models != "" {
			if err := model.StageProviderEndpoint(node, node.DesiredEndpoint); err != nil {
				return err
			}
		}
	}
	if err := writeProviderPolicy(ctx, nil); err != nil {
		return err
	}
	providerStopped = !configured
	policyReady.Store(configured)
	if !configured {
		retryProviderCleanup(ctx)
		return ErrProviderUnavailable
	}
	return nil
}

func PublishProviderEndpoint(ctx context.Context, id int, request ProviderEndpoint) (*ProviderEndpoint, error) {
	providerWriter.Lock()
	defer providerWriter.Unlock()
	node, err := model.GetProviderNode(id)
	if err != nil {
		return nil, err
	}
	if node.ContractVersion != 1 || node.Status == model.ProviderNodeStatusRevoked {
		return nil, ErrProviderEnrollInvalid
	}
	return publishProviderEndpoint(ctx, node, request, false)
}

// Call with providerWriter held. A rejected client input preserves the old
// grant. A previously valid binding that fails its background audit closes.
func publishProviderEndpoint(ctx context.Context, node *model.ProviderNode, req ProviderEndpoint, audit bool) (*ProviderEndpoint, error) {
	addr, err := canonicalProviderEndpoint(req)
	if err != nil {
		return nil, err
	}
	if !ProviderNetworkReady() {
		return nil, ErrProviderUnavailable
	}
	req.URL = "http://" + addr.String()
	device, err := verifyProviderOwner(ctx, node, addr.Addr())
	if err != nil {
		if audit {
			ProviderEgressClose(node.Id)
			if node.EffectiveEndpoint != "" {
				if stageErr := model.StageProviderEndpoint(node, node.DesiredEndpoint); stageErr != nil {
					closeProviderNetwork()
					return nil, stageErr
				}
				if aclErr := writeProviderPolicy(ctx, nil); aclErr != nil {
					closeProviderNetwork()
					return nil, aclErr
				}
			}
		}
		return nil, err
	}
	if node.HeadscaleNodeId != device.Id || node.TailnetIp != addr.Addr().String() {
		if err := model.SetProviderNodeTailnet(node, device.Id, addr.Addr().String()); err != nil {
			return nil, err
		}
		node.HeadscaleNodeId, node.TailnetIp = device.Id, addr.Addr().String()
	}
	if node.EffectiveEndpoint == req.URL && EffectiveProviderEndpoint(node) != nil {
		if !audit {
			expected, err := desiredProviderPolicy(nil)
			if err == nil {
				err = checkProviderPolicy(ctx, expected)
			}
			if err != nil {
				closeProviderNetwork()
				return nil, err
			}
		}
		return &req, nil
	}

	ProviderEgressClose(node.Id)
	if err := model.StageProviderEndpoint(node, req.URL); err != nil {
		closeProviderNetwork()
		return nil, err
	}
	node.EndpointGeneration++
	node.DesiredEndpoint, node.EffectiveEndpoint = req.URL, ""
	// First commit and read back a policy without either address.
	if err := writeProviderPolicy(ctx, nil); err != nil {
		closeProviderNetwork()
		return nil, err
	}
	if err = writeProviderPolicy(ctx, node); err == nil {
		err = providerProve(ctx, node.Id, device.Id, node.EndpointGeneration, req.URL)
	}
	if err == nil {
		_, err = verifyProviderOwner(ctx, node, addr.Addr())
		if errors.Is(err, ErrProviderEndpointAddress) {
			err = errors.New("device identity changed during policy publication")
		}
	}
	if err == nil {
		var expected string
		expected, err = desiredProviderPolicy(node)
		if err == nil {
			err = checkProviderPolicy(ctx, expected)
		}
	}
	if err == nil {
		err = model.CommitProviderEndpoint(node)
	}
	if err == nil {
		ProviderEgressOpen(node.Id, device.Id, node.EndpointGeneration, req.URL)
		if ProviderEgressMatches(node.Id, device.Id, node.EndpointGeneration, req.URL) {
			return &req, nil
		}
		err = ErrProviderUnavailable
	}
	// Cancellation of the agent request cannot cancel withdrawal of an
	// unconfirmed grant. On an uncertain rollback the entire gateway closes.
	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if cleanupErr := writeProviderPolicy(rollback, nil); cleanupErr != nil {
		closeProviderNetwork()
		return nil, errors.Join(err, cleanupErr)
	}
	return nil, err
}
