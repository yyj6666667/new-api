package openai

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestProviderRelayFlushesFirstFrameBeforeNextEvent(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	finish := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer source.Close()
	e := gin.New()
	e.GET("/", func(c *gin.Context) {
		req, _ := http.NewRequestWithContext(c.Request.Context(), "GET", source.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			c.Status(502)
			return
		}
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"}, Provider: &relaycommon.ProviderDispatch{}, RelayMode: relayconstant.RelayModeChatCompletions, IsStream: true, DisablePing: true, RelayFormat: types.RelayFormatOpenAI}
		_, _ = OaiStreamHandler(c, info, resp)
	})
	gateway := httptest.NewServer(e)
	defer gateway.Close()
	defer close(finish)
	cl := &http.Client{Timeout: 3 * time.Second}
	res, err := cl.Get(gateway.URL)
	require.NoError(t, err)
	defer res.Body.Close()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "first")
}

func TestProviderRelayUsageEstimateNonstream(t *testing.T) {
	c, _, resp, info := newResponsesChatTestContext(t, "", false)
	info.RelayMode = relayconstant.RelayModeChatCompletions
	info.Provider = &relaycommon.ProviderDispatch{}
	resp.Body = io.NopCloser(strings.NewReader(`{"id":"r","model":"gpt-test","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	info.SetEstimatePromptTokens(4)
	usage, err := OpenaiHandler(c, info, resp)
	require.Nil(t, err)
	require.Equal(t, 4, usage.PromptTokens)
	require.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
}

type cancelAfterProviderFrame struct {
	gin.ResponseWriter
	cancel context.CancelFunc
}

func (w cancelAfterProviderFrame) Flush() { w.ResponseWriter.Flush(); w.cancel() }

func TestProviderRelayCancelledUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 10
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	cases := []struct {
		name, frame          string
		estimated, hasCharge bool
		completion           int
	}{
		{"no output", `{"choices":[{"delta":{"role":"assistant"}}]}`, false, false, 0},
		{"partial output", `{"choices":[{"delta":{"content":"partial answer"}}]}`, true, true, 0},
		{"reported usage", `{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`, false, true, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _, resp, info := newResponsesChatTestContext(t, "", true)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			c.Writer = cancelAfterProviderFrame{c.Writer, cancel}
			info.RelayMode = relayconstant.RelayModeChatCompletions
			info.Provider = &relaycommon.ProviderDispatch{}
			info.SetEstimatePromptTokens(5)
			pr, pw := io.Pipe()
			resp.Body = pr
			go func() { _, _ = io.WriteString(pw, "data: "+tc.frame+"\n\n"); <-ctx.Done(); pw.Close() }()
			usage, err := OaiStreamHandler(c, info, resp)
			if !tc.hasCharge {
				require.NotNil(t, err)
				require.Nil(t, usage)
				return
			}
			require.Nil(t, err)
			require.NotNil(t, usage)
			require.Equal(t, 5, usage.PromptTokens)
			if tc.completion > 0 {
				require.Equal(t, tc.completion, usage.CompletionTokens)
			} else {
				require.Positive(t, usage.CompletionTokens)
			}
			require.Equal(t, tc.estimated, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
		})
	}
}
