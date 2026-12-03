package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEmptyResponseContext() (*gin.Context, *relaycommon.RelayInfo) {
	gin.SetMode(gin.TestMode)
	if constant.StreamingTimeout == 0 {
		constant.StreamingTimeout = 30
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
}

func TestOaiStreamHandlerEmptyUpstreamStreamIsNotBilled(t *testing.T) {
	for name, body := range map[string]string{
		"zero bytes":         "",
		"non-sse error body": `{"error":{"message":"upstream failed"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, info := newEmptyResponseContext()
			info.IsStream = true
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}

			usage, apiErr := OaiStreamHandler(c, info, resp)

			require.NotNil(t, apiErr)
			assert.Nil(t, usage)
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		})
	}
}

func TestOaiStreamHandlerKeepsStreamWithDataFrames(t *testing.T) {
	c, info := newEmptyResponseContext()
	info.IsStream = true
	body := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}

	usage, apiErr := OaiStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
}

func TestOpenaiHandlerEmptyBodyIsNotBilled(t *testing.T) {
	c, info := newEmptyResponseContext()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(" \n"))}

	usage, apiErr := OpenaiHandler(c, info, resp)

	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
}
