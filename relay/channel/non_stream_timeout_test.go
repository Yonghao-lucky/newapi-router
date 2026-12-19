package channel

import (
	"context"
	"github.com/QuantumNous/new-api/service/ai_router"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNonStreamRelayDeadline(t *testing.T) {
	old, oldHeader := common.NonStreamTimeout, common.RelayResponseHeaderTimeout
	defer func() {
		common.NonStreamTimeout, common.RelayResponseHeaderTimeout = old, oldHeader
		service.ResetProxyClientCache()
		service.InitHttpClient()
	}()
	common.NonStreamTimeout, common.RelayResponseHeaderTimeout = 3600, 600
	service.ResetProxyClientCache()
	service.InitHttpClient()
	initial := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	stream, cancel := common.WithNonStreamDeadline(initial, true)
	require.Nil(t, cancel)
	require.Same(t, initial, stream)
	req, stop := common.WithNonStreamDeadline(initial, false)
	require.NotNil(t, stop)
	defer stop()
	deadline, ok := req.Context().Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(time.Hour), deadline, time.Second)
	settings := dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1}
	normal, err := service.GetHttpClientWithProxySettings("", settings)
	require.NoError(t, err)
	timed, err := service.GetRouterHttpClient("", settings)
	require.NoError(t, err)
	require.NotSame(t, normal, timed)
	require.Equal(t, 600*time.Second, normal.Transport.(*http.Transport).ResponseHeaderTimeout)
	require.Zero(t, timed.Transport.(*http.Transport).ResponseHeaderTimeout)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"ok\":true}")
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
	info.ChannelSetting = settings
	for _, path := range []string{"/json", "/hold"} {
		up, err := http.NewRequest("POST", srv.URL+path, http.NoBody)
		require.NoError(t, err)
		resp, err := DoRequest(c, up, info)
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
		if path == "/json" {
			b, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, "{\"ok\":true}", string(b))
		} else {
			stop()
			_, err := io.ReadAll(resp.Body)
			require.ErrorIs(t, err, context.Canceled)
		}
		_ = resp.Body.Close()
	}
	common.NonStreamTimeout = 0
	original, off := common.WithNonStreamDeadline(initial, false)
	require.Nil(t, off)
	require.Same(t, initial, original)
}

func TestVideoStreamModeInspection(t *testing.T) {
	for _, tc := range []struct {
		suffix string
		stream bool
	}{
		{"", false}, {",\"stream\":false", false}, {",\"stream\":true", true}, {",\"stream\":null", false},
	} {
		body := "{\"model\":\"model\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]" + tc.suffix + "}"
		result, err := ai_router.InspectChatRequestWithValidation(strings.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, tc.stream, result.Stream)
	}
}
