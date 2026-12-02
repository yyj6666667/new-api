package service

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"golang.org/x/net/proxy"
)

var errProviderRouteClosed = errors.New("provider endpoint is unavailable")

func providerEndpointAddress(endpointURL string) (netip.AddrPort, error) {
	u, err := url.Parse(endpointURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return netip.AddrPort{}, errProviderRouteClosed
	}
	addr, err := netip.ParseAddrPort(u.Host)
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" || addr.Addr().Is4In6() || (!providerTailV4.Contains(addr.Addr()) && !providerTailV6.Contains(addr.Addr())) {
		return netip.AddrPort{}, errProviderRouteClosed
	}
	return addr, nil
}

var providerTailV4 = netip.MustParsePrefix("100.64.0.0/10")
var providerTailV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func providerSOCKS() (proxy.ContextDialer, error) {
	u, err := url.Parse(operation_setting.GetHeadscaleConfig().TailnetProxy)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errProviderRouteClosed
	}
	addr, err := netip.ParseAddrPort(u.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
		return nil, errProviderRouteClosed
	}
	d, err := proxy.SOCKS5("tcp", addr.String(), nil, &net.Dialer{})
	if err != nil {
		return nil, errProviderRouteClosed
	}
	return d.(proxy.ContextDialer), nil
}

func ProviderTransportReady() bool {
	p := os.Getenv("DIBU_PROVIDER_TAILSCALE_SOCKET")
	if !filepath.IsAbs(p) {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	_, err = providerSOCKS()
	return err == nil
}

type providerGrant struct {
	device     string
	generation int64
	endpoint   string
	addr       netip.AddrPort
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	conns      map[*providerConn]struct{}
	transport  *http.Transport
}

var providerGrants = struct {
	sync.Mutex
	nodes map[int]*providerGrant
}{nodes: map[int]*providerGrant{}}

func (g *providerGrant) matches(device string, generation int64, endpoint string) bool {
	return g != nil && g.device == device && g.generation == generation && g.endpoint == endpoint
}

func ProviderEgressMatches(nodeID int, deviceID string, generation int64, endpointURL string) bool {
	providerGrants.Lock()
	defer providerGrants.Unlock()
	return providerGrants.nodes[nodeID].matches(deviceID, generation, endpointURL)
}

// The coordinator serializes a node's proof, publication and revocation. Each
// new grant owns a separate transport, even if the address is reused.
func ProviderEgressOpen(nodeID int, deviceID string, generation int64, endpointURL string) {
	providerGrants.Lock()
	defer providerGrants.Unlock()
	old := providerGrants.nodes[nodeID]
	if old.matches(deviceID, generation, endpointURL) {
		return
	}
	if old != nil {
		delete(providerGrants.nodes, nodeID)
		old.close()
	}
	addr, err := providerEndpointAddress(endpointURL)
	if err != nil || nodeID <= 0 || deviceID == "" || generation <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &providerGrant{device: deviceID, generation: generation, endpoint: endpointURL, addr: addr, ctx: ctx, cancel: cancel, conns: map[*providerConn]struct{}{}}
	g.transport = &http.Transport{DialContext: g.dial, DisableKeepAlives: true}
	providerGrants.nodes[nodeID] = g
}

func (g *providerGrant) close() {
	g.mu.Lock()
	g.cancel()
	for c := range g.conns {
		c.Conn.Close()
		delete(g.conns, c)
	}
	g.mu.Unlock()
	g.transport.CloseIdleConnections()
}

func ProviderEgressClose(nodeID int) {
	providerGrants.Lock()
	defer providerGrants.Unlock()
	if g := providerGrants.nodes[nodeID]; g != nil {
		delete(providerGrants.nodes, nodeID)
		g.close()
	}
}

func ProviderEgressCloseAll() {
	providerGrants.Lock()
	defer providerGrants.Unlock()
	for id, g := range providerGrants.nodes {
		delete(providerGrants.nodes, id)
		g.close()
	}
}

type providerConn struct {
	net.Conn
	grant *providerGrant
}

func (c *providerConn) Close() error {
	c.grant.mu.Lock()
	delete(c.grant.conns, c)
	c.grant.mu.Unlock()
	return c.Conn.Close()
}

func (g *providerGrant) dial(ctx context.Context, network, address string) (net.Conn, error) {
	a, err := netip.ParseAddrPort(address)
	if err != nil || network != "tcp" || a != g.addr || g.ctx.Err() != nil || !ProviderNetworkReady() {
		return nil, errProviderRouteClosed
	}
	d, err := providerSOCKS()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, providerProbeTimeout)
	stop := context.AfterFunc(g.ctx, cancel)
	defer cancel()
	defer stop()
	conn, err := d.DialContext(ctx, "tcp", g.addr.String())
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		conn.Close()
		return nil, errProviderRouteClosed
	}
	c := &providerConn{Conn: conn, grant: g}
	g.conns[c] = struct{}{}
	return c, nil
}

func (g *providerGrant) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "http" || req.URL.User != nil || req.URL.Opaque != "" || req.URL.Host != g.addr.String() || (req.Host != "" && req.Host != req.URL.Host) || req.Method == http.MethodConnect || g.ctx.Err() != nil || !ProviderNetworkReady() {
		return nil, errProviderRouteClosed
	}
	return g.transport.RoundTrip(req)
}

func providerBoundClient(nodeID int, generation int64, endpoint string, timeout time.Duration) (*http.Client, error) {
	providerGrants.Lock()
	defer providerGrants.Unlock()
	g := providerGrants.nodes[nodeID]
	if g == nil || (generation != 0 && g.generation != generation) || g.endpoint != endpoint || !ProviderNetworkReady() {
		return nil, errProviderRouteClosed
	}
	return &http.Client{Transport: g, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func ProviderProbeHTTPClient(nodeID int, generation int64, endpointURL string) (*http.Client, error) {
	if generation <= 0 {
		return nil, errProviderRouteClosed
	}
	return providerBoundClient(nodeID, generation, endpointURL, providerProbeTimeout)
}

type providerRelayTransport struct {
	grant                      *providerGrant
	nodeID, ownerID, channelID int
	model                      string
}

type providerRelayTarget struct {
	Id, UserId                             int
	EndpointGeneration                     int64
	HeadscaleNodeId, Models, ChannelModels string
}

func providerActiveTarget(ctx context.Context, channelID int, endpointURL, requestedModel string) (providerRelayTarget, error) {
	var target providerRelayTarget
	if requestedModel == "" || model.DB == nil {
		return target, errProviderRouteClosed
	}
	err := model.DB.WithContext(ctx).Model(&model.ProviderNode{}).
		Select("provider_nodes.id, provider_nodes.user_id, provider_nodes.headscale_node_id, provider_nodes.endpoint_generation, provider_nodes.models, channels.models AS channel_models").
		Joins("JOIN channels ON channels.id = provider_nodes.channel_id AND channels.provider_node_id = provider_nodes.id").
		Where("channels.id = ? AND channels.status = ? AND channels.type = ? AND channels.tag = ? AND channels.base_url = ?", channelID, common.ChannelStatusEnabled, constant.ChannelTypeOpenAI, providerChannelTag, endpointURL).
		Where("provider_nodes.contract_version = ? AND provider_nodes.status = ? AND provider_nodes.online = ? AND provider_nodes.effective_endpoint = ?", 1, model.ProviderNodeStatusActive, true, endpointURL).
		Take(&target).Error
	if err != nil || !slices.Contains(strings.Split(target.Models, ","), requestedModel) || !slices.Contains(strings.Split(target.ChannelModels, ","), requestedModel) {
		return providerRelayTarget{}, errProviderRouteClosed
	}
	return target, nil
}

func (rt *providerRelayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.grant.ctx.Err() != nil {
		return nil, errProviderRouteClosed
	}
	target, err := providerActiveTarget(req.Context(), rt.channelID, rt.grant.endpoint, rt.model)
	if err != nil || target.Id != rt.nodeID || target.UserId != rt.ownerID || !rt.grant.matches(target.HeadscaleNodeId, target.EndpointGeneration, rt.grant.endpoint) {
		return nil, errProviderRouteClosed
	}
	return rt.grant.RoundTrip(req)
}

func ProviderRelayHTTPClient(channelID int, endpointURL, requestedModel string) (*http.Client, error) {
	target, err := providerActiveTarget(context.Background(), channelID, endpointURL, requestedModel)
	if err != nil {
		return nil, err
	}
	client, err := providerBoundClient(target.Id, target.EndpointGeneration, endpointURL, 0)
	if err != nil {
		return nil, err
	}
	g := client.Transport.(*providerGrant)
	if !g.matches(target.HeadscaleNodeId, target.EndpointGeneration, endpointURL) {
		return nil, errProviderRouteClosed
	}
	client.Transport = &providerRelayTransport{grant: g, nodeID: target.Id, ownerID: target.UserId, channelID: channelID, model: requestedModel}
	return client, nil
}

func providerLocalRequest(ctx context.Context, method, path string) (*http.Response, error) {
	socket := os.Getenv("DIBU_PROVIDER_TAILSCALE_SOCKET")
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}
	req, err := http.NewRequestWithContext(ctx, method, "http://local-tailscaled.sock/localapi/v0/"+path, nil)
	if err != nil {
		return nil, err
	}
	// No redirect, ambient proxy, or network fallback from this local socket.
	return transport.RoundTrip(req)
}

func ProviderGatewayIdentity(ctx context.Context) (string, []netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, providerProbeTimeout)
	defer cancel()
	resp, err := providerLocalRequest(ctx, http.MethodGet, "status?peers=false")
	if err != nil {
		return "", nil, errProviderRouteClosed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, errProviderRouteClosed
	}
	var status struct {
		BackendState string
		Self         struct {
			ID           string
			Tags         []string
			TailscaleIPs []netip.Addr
		}
	}
	if err := common.DecodeJson(io.LimitReader(resp.Body, 1<<20), &status); err != nil {
		return "", nil, errProviderRouteClosed
	}
	if status.BackendState != "Running" || status.Self.ID == "" || !slices.Equal(status.Self.Tags, []string{"tag:dibu-gateway"}) || len(status.Self.TailscaleIPs) == 0 {
		return "", nil, errProviderRouteClosed
	}
	for _, ip := range status.Self.TailscaleIPs {
		if !providerTailV4.Contains(ip) && !providerTailV6.Contains(ip) {
			return "", nil, errProviderRouteClosed
		}
	}
	return status.Self.ID, status.Self.TailscaleIPs, nil
}

// ProviderEndpointProof verifies the coordinator's already identity-checked
// destination through the gateway's own tailscaled. Its SOCKS server reports
// both policy rejection and refusal as failures. Only a matching TCP reset
// returned over WireGuard can positively attest a closed endpoint.
func ProviderEndpointProof(ctx context.Context, nodeID int, deviceID string, generation int64, endpointURL string) error {
	target, err := providerEndpointAddress(endpointURL)
	if err != nil || nodeID <= 0 || deviceID == "" || generation <= 0 || !ProviderTransportReady() {
		return errProviderRouteClosed
	}
	d, err := providerSOCKS()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*providerProbeTimeout)
	defer cancel()
	// A dial started before the latest netmap is installed can remain on the
	// obsolete route until its timeout. Use fresh attempts within one proof
	// window, while the coordinator keeps the candidate policy installed.
	tryConnect := func() bool {
		attempt, done := context.WithTimeout(ctx, time.Second)
		defer done()
		conn, err := d.DialContext(attempt, "tcp", target.String())
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}
	// The normal case sends a bare TCP connect and never opens a capture.
	if tryConnect() {
		return nil
	}
	if ctx.Err() != nil {
		return errProviderRouteClosed
	}
	// Retry the failed connection under observation. Only the authenticated
	// peer packet path can attest a closed socket.
	resp, capErr := providerLocalRequest(ctx, http.MethodPost, "debug-capture")
	var resets <-chan bool
	if capErr == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			found := make(chan bool, 1)
			resets = found
			go func() { found <- providerPeerReset(resp.Body, target) }()
		}
	}
	connected := make(chan struct{}, 1)
	go func() {
		retry := time.NewTicker(250 * time.Millisecond)
		defer retry.Stop()
		for {
			if tryConnect() {
				connected <- struct{}{}
				return
			}
			select {
			case <-retry.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-connected:
			return nil
		case ok := <-resets:
			if ok {
				return nil
			}
			resets = nil
		case <-ctx.Done():
			return errProviderRouteClosed
		}
	}
}

// Tailscale USER0 records contain a capture direction and optional SNAT and
// DNAT metadata followed by a layer-3 packet. Only inspect the header prefix,
// never persist a capture or log its contents. Discard other packets outright.
func providerPeerReset(r io.Reader, target netip.AddrPort) bool {
	var header [24]byte
	le := binary.LittleEndian
	if _, err := io.ReadFull(r, header[:]); err != nil || le.Uint32(header[:]) != 0xa1b2c3d4 || le.Uint16(header[4:]) != 2 || le.Uint16(header[6:]) != 4 || le.Uint32(header[20:]) != 147 {
		return false
	}
	var src netip.AddrPort
	var wantAck uint32
	var prefix [164]byte // Tailscale metadata, maximum IPv4 header, TCP header.
	for {
		if _, err := io.ReadFull(r, header[:16]); err != nil {
			return false
		}
		n := le.Uint32(header[8:])
		if n < 4 || n > 131072 || n != le.Uint32(header[12:]) {
			return false
		}
		head := min(n, uint32(len(prefix)))
		if _, err := io.ReadFull(r, prefix[:head]); err != nil {
			return false
		}
		if _, err := io.CopyN(io.Discard, r, int64(n-head)); err != nil {
			return false
		}
		b := prefix[:head]
		path := le.Uint16(b)
		if path != 1 && path != 3 {
			continue
		}
		// The configured endpoint is a literal address, with no subnet routes
		// or NAT. Treat records from other capture modes as inconclusive.
		if b[2] != 0 || b[3] != 0 {
			continue
		}
		s, d, seq, ack, flags, ok := providerTCPHeader(b[4:], int(n)-4)
		if !ok {
			continue
		}
		// The SOCKS daemon originates this SYN in its userspace network stack.
		if path == 3 && flags == 0x02 && d == target {
			src, wantAck = s, seq+1
		}
		if path == 1 && flags == 0x14 && s == target && d == src && src.IsValid() && ack == wantAck {
			return true
		}
	}
}

func providerTCPHeader(b []byte, total int) (src, dst netip.AddrPort, seq, ack uint32, flags byte, ok bool) {
	if len(b) < 20 {
		return
	}
	be := binary.BigEndian
	var s, d netip.Addr
	var off int
	switch b[0] >> 4 {
	case 4:
		off = int(b[0]&15) * 4
		if off < 20 || b[9] != 6 || be.Uint16(b[6:])&0x3fff != 0 || int(be.Uint16(b[2:])) != total {
			return
		}
		s = netip.AddrFrom4([4]byte(b[12:16]))
		d = netip.AddrFrom4([4]byte(b[16:20]))
	case 6:
		off = 40
		if len(b) < off || b[6] != 6 || int(be.Uint16(b[4:]))+off != total {
			return
		}
		s = netip.AddrFrom16([16]byte(b[8:24]))
		d = netip.AddrFrom16([16]byte(b[24:40]))
	default:
		return
	}
	if len(b) < off+20 {
		return
	}
	tcp := b[off:]
	size := int(tcp[12]>>4) * 4
	if size < 20 || size+off != total {
		return
	}
	return netip.AddrPortFrom(s, be.Uint16(tcp)), netip.AddrPortFrom(d, be.Uint16(tcp[2:])), be.Uint32(tcp[4:]), be.Uint32(tcp[8:]), tcp[13], true
}
