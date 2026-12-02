package channel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestProviderRelayRequestCancelsBeforeHeadersAndIsolatesCredentials(t *testing.T) {
	entered := make(chan http.Header, 1)
	cancelled := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		entered <- r.Header.Clone()
		<-r.Context().Done()
		close(cancelled)
	}))
	defer node.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequestWithContext(parent, http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Authorization", "Bearer customer")
	c.Request.Header.Set("Cookie", "session=test")
	c.Request.Header.Set("X-Customer-Secret", "test")
	info := &relaycommon.RelayInfo{OriginModelName: "m", RelayMode: relayconstant.RelayModeChatCompletions, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, UpstreamModelName: "m", HeadersOverride: map[string]any{"X-Injected": "test"}}, Provider: &relaycommon.ProviderDispatch{ModelName: "m", ChannelID: 1, BaseURL: node.URL, NodeKey: "node-key", Client: node.Client()}}
	done := make(chan error, 1)
	go func() { _, err := DoApiRequest(nil, c, info, strings.NewReader(`{"model":"m"}`)); done <- err }()
	select {
	case headers := <-entered:
		require.Equal(t, "Bearer node-key", headers.Get("Authorization"))
		require.Empty(t, headers.Get("Cookie"))
		require.Empty(t, headers.Get("X-Customer-Secret"))
		require.Empty(t, headers.Get("X-Injected"))
	case <-time.After(3 * time.Second):
		t.Fatal("node did not receive the request")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not see cancellation before headers")
	}
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("relay remained blocked")
	}
}

func TestProviderRelayResponsesStopsAtRedirect(t *testing.T) {
	called := make(chan bool, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called <- true }))
	defer other.Close()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer node.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "m", RelayMode: relayconstant.RelayModeResponses, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, UpstreamModelName: "m"}, Provider: &relaycommon.ProviderDispatch{ModelName: "m", ChannelID: 1, BaseURL: node.URL, NodeKey: "node-key", Client: node.Client()}}
	resp, err := DoApiRequest(nil, c, info, strings.NewReader(`{"model":"m"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 307, resp.StatusCode)
	select {
	case <-called:
		t.Fatal("provider redirect followed")
	default:
	}
}

func TestProviderRelayChecksFinalBodyModel(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("mismatched body was sent") }))
	defer node.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "catalog", RelayMode: relayconstant.RelayModeChatCompletions, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, UpstreamModelName: "catalog"}, Provider: &relaycommon.ProviderDispatch{ModelName: "catalog", ChannelID: 1, BaseURL: node.URL, Client: node.Client()}}
	for _, body := range []string{`{"model":"different"}`, `{"model":"catalog","model":"different"}`, `{"model":"catalog","other":{"model":"different"},"Model":"different"}`, `{"other":{"model":"catalog"}}`} {
		_, err := DoApiRequest(nil, c, info, strings.NewReader(body))
		require.Error(t, err)
	}
}
