package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProviderTargetIsALiteralTailnetSocket(t *testing.T) {
	for _, u := range []string{"http://100.64.0.1:1", "http://[fd7a:115c:a1e0::1]:65535"} {
		if _, err := providerEndpointAddress(u); err != nil {
			t.Fatal(u, err)
		}
	}
	for _, u := range []string{"http://127.0.0.1:80", "http://localhost:12", "https://100.64.0.1:88", "http://100.64.0.1:0", "http://100.64.0.1:65536", "http://100.64.0.1", "http://user@100.64.0.1:42", "http://100.64.0.1:42/else", "http://100.64.0.1:42?q", "http://[::ffff:100.64.0.1]:88"} {
		if _, err := providerEndpointAddress(u); err == nil {
			t.Fatal("accepted", u)
		}
	}
}

func TestProviderRevocationClosesTheActiveGeneration(t *testing.T) {
	const node = 8789
	const ep = "http://100.64.0.9:4242"
	ProviderEgressOpen(node, "device-a", 1, ep)
	t.Cleanup(func() { ProviderEgressClose(node) })
	g := providerGrants.nodes[node]
	if !ProviderEgressMatches(node, "device-a", 1, ep) || ProviderEgressMatches(node, "device-b", 1, ep) {
		t.Fatal("identity did not match")
	}
	c, peer := net.Pipe()
	defer peer.Close()
	c1 := &providerConn{Conn: c, grant: g}
	g.conns[c1] = struct{}{}
	ProviderEgressOpen(node, "device-a", 1, ep)
	if providerGrants.nodes[node] != g {
		t.Fatal("idempotent grant interrupted")
	}
	ProviderEgressClose(node)
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err == nil {
		if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Fatalf("old stream still accessible: %d, %v", n, err)
		}
	}
	if g.ctx.Err() == nil || ProviderEgressMatches(node, "device-a", 1, ep) {
		t.Fatal("old grant still usable")
	}
	ProviderEgressOpen(node, "device-a", 2, ep)
	if providerGrants.nodes[node] == g || g.ctx.Err() == nil {
		t.Fatal("old grant reused")
	}
}

func TestProviderResetRequiresPeerResponseToMatchingSYN(t *testing.T) {
	target := netip.MustParseAddrPort("100.64.0.9:65535")
	local := netip.MustParseAddrPort("100.64.0.1:52444")
	be, le := binary.BigEndian, binary.LittleEndian
	frame := func(path uint16, s, d netip.AddrPort, seq, ack uint32, flags byte) []byte {
		b := make([]byte, 16+4+40)
		le.PutUint32(b[8:], 44)
		le.PutUint32(b[12:], 44)
		le.PutUint16(b[16:], path)
		ip := b[20:]
		ip[0] = 0x45
		ip[9] = 6
		be.PutUint16(ip[2:], 40)
		copy(ip[12:], s.Addr().AsSlice())
		copy(ip[16:], d.Addr().AsSlice())
		tcp := ip[20:]
		be.PutUint16(tcp, s.Port())
		be.PutUint16(tcp[2:], d.Port())
		be.PutUint32(tcp[4:], seq)
		be.PutUint32(tcp[8:], ack)
		tcp[12], tcp[13] = 0x50, flags
		return b
	}
	syn := frame(3, local, target, 1234, 0, 2)
	reset := frame(1, target, local, 0, 1235, 0x14)
	test := func(want bool, frames ...[]byte) {
		t.Helper()
		var hdr [24]byte
		le.PutUint32(hdr[:], 0xa1b2c3d4)
		le.PutUint16(hdr[4:], 2)
		le.PutUint16(hdr[6:], 4)
		le.PutUint32(hdr[20:], 147)
		var trace bytes.Buffer
		trace.Write(hdr[:])
		for _, f := range frames {
			trace.Write(f)
		}
		if providerPeerReset(&trace, target) != want {
			t.Fatalf("wanted %t", want)
		}
	}
	test(true, syn, reset)
	test(false, reset)
	test(false, frame(0, local, target, 1234, 0, 2), reset)
	test(false, syn, frame(2, target, local, 0, 1235, 0x14)) // local synthesized rejection
	test(false, syn, frame(1, target, local, 0, 1234, 0x14))
	test(false, syn, frame(1, target, netip.AddrPortFrom(local.Addr(), 9), 0, 1235, 0x14))
	test(false, syn, frame(1, target, local, 0, 1235, 0x10))
	test(false, syn, reset[:23])
}

func TestProviderNativeEndpoint(t *testing.T) {
	endpoint := os.Getenv("DIBU_FIXTURE_ENDPOINT")
	if endpoint == "" {
		t.Skip("started by tests/provider/native_tailnet.py")
	}
	id, ips, err := ProviderGatewayIdentity(context.Background())
	if err != nil || id == "" || !slices.Contains(ips, netip.MustParseAddr(os.Getenv("DIBU_FIXTURE_GATEWAY_IP"))) {
		t.Fatalf("gateway identity not confirmed: %v", err)
	}
	err = ProviderEndpointProof(context.Background(), 1, os.Getenv("DIBU_FIXTURE_DEVICE"), 1, endpoint)
	wantOK := os.Getenv("DIBU_FIXTURE_EXPECT") == "ok"
	if (err == nil) != wantOK {
		t.Fatalf("endpoint proof success=%t, expected %t", err == nil, wantOK)
	}
}

func TestProviderRelayRejectsChangedChannelType(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "relay.sqlite")), &gorm.Config{})
	require.NoError(t, err)
	sqldb, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })
	old := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = old })
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.ProviderNode{}))
	const id, channelID = 23, 17
	endpoint, tag := "http://100.64.0.23:441", providerChannelTag
	channel := &model.Channel{Id: channelID, ProviderNodeID: id, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, BaseURL: &endpoint, Tag: &tag, Models: "fixture"}
	require.NoError(t, db.Create(channel).Error)
	node := &model.ProviderNode{Id: id, UserId: 4, HeadscaleNodeId: "3", ChannelId: channelID, Status: model.ProviderNodeStatusActive, Online: true, ContractVersion: 1, Models: "fixture", EndpointGeneration: 2, EffectiveEndpoint: endpoint}
	require.NoError(t, db.Create(node).Error)
	_, err = providerActiveTarget(context.Background(), channelID, endpoint, "fixture")
	require.NoError(t, err)
	ProviderEgressOpen(id, node.HeadscaleNodeId, 2, endpoint)
	t.Cleanup(func() { ProviderEgressClose(id) })
	client := &http.Client{Transport: &providerRelayTransport{grant: providerGrants.nodes[id], nodeID: id, ownerID: 4, channelID: channelID, model: "fixture"}}
	require.NoError(t, db.Model(channel).Update("type", constant.ChannelTypeTaskPlugin).Error)
	_, err = providerActiveTarget(context.Background(), channelID, endpoint, "fixture")
	require.ErrorIs(t, err, errProviderRouteClosed)
	_, err = ProviderRelayHTTPClient(channelID, endpoint, "fixture")
	require.ErrorIs(t, err, errProviderRouteClosed)
	_, err = client.Post(endpoint+"/v1/chat/completions", "application/json", nil)
	require.ErrorIs(t, err, errProviderRouteClosed)
}
