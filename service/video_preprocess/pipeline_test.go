package video_preprocess

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	ai_router "github.com/QuantumNous/new-api/service/ai_router"
	"github.com/QuantumNous/new-api/setting/video_preprocess_setting"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// videoBody builds a Chat Completions request with existing images, one
// video_url part per given URL and leading/trailing text parts, so ordering
// can be asserted after the rewrite.
func videoBody(model string, existingImages int, urls ...string) string {
	var b strings.Builder
	b.WriteString(`{"model":"` + model + `","messages":[{"role":"user","content":[`)
	b.WriteString(`{"type":"text","text":"before"}`)
	for range existingImages {
		b.WriteString(`,{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}}`)
	}
	for _, url := range urls {
		b.WriteString(`,{"type":"video_url","video_url":{"url":"` + url + `"}}`)
	}
	b.WriteString(`,{"type":"text","text":"after"}]}]}`)
	return b.String()
}

// engineLimits points the media engine at t.TempDir and the smallest sane
// budgets so the tests stay fast.
func engineLimits(t *testing.T) MediaLimits {
	t.Helper()
	return MediaLimits{
		TempRoot:            t.TempDir(),
		MaxFramesPerRequest: 60,
		MinFramesPerVideo:   1,
	}
}

func TestAllocateFrameBudget(t *testing.T) {
	t.Run("minimum honored for many videos", func(t *testing.T) {
		budget, err := allocateFrameBudget(6, 2, 32, []VideoBudgetInput{
			{VideoIndex: 1, DurationSeconds: 5},
			{VideoIndex: 2, DurationSeconds: 5},
			{VideoIndex: 3, DurationSeconds: 5},
		})
		require.NoError(t, err)
		assert.Equal(t, 6, budget.TotalFrames)
		for _, plan := range budget.Videos {
			assert.Equal(t, 2, plan.Frames)
		}
	})

	t.Run("longer video gets larger share", func(t *testing.T) {
		budget, err := allocateFrameBudget(30, 4, 32, []VideoBudgetInput{
			{VideoIndex: 1, DurationSeconds: 10},
			{VideoIndex: 2, DurationSeconds: 600},
		})
		require.NoError(t, err)
		assert.Equal(t, 30, budget.TotalFrames)
		short := budget.Videos[0].Frames
		long := budget.Videos[1].Frames
		assert.Greater(t, long, short, "sqrt(duration) weight: %v", budget.Videos)
		// The per-video default target caps the long video's share.
		assert.LessOrEqual(t, long, 32)
	})

	t.Run("insufficient capacity is rejected", func(t *testing.T) {
		_, err := allocateFrameBudget(3, 2, 32, []VideoBudgetInput{
			{VideoIndex: 1}, {VideoIndex: 2},
		})
		require.Error(t, err)
		assert.Equal(t, CodeImageLimitExceeded, CodeOf(err))
	})

	t.Run("no videos needs no capacity", func(t *testing.T) {
		budget, err := allocateFrameBudget(0, 2, 32, nil)
		require.NoError(t, err)
		assert.Equal(t, 0, budget.TotalFrames)
	})

	t.Run("total never exceeds available", func(t *testing.T) {
		for available := range 40 {
			budget, err := allocateFrameBudget(available, 1, 60, []VideoBudgetInput{
				{VideoIndex: 1, DurationSeconds: 3},
				{VideoIndex: 2, DurationSeconds: 900},
			})
			if available < 2 {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			assert.LessOrEqual(t, budget.TotalFrames, available)
		}
	})
}

func TestBuildEngineConfigMapping(t *testing.T) {
	settings := video_preprocess_setting.DefaultSettings()
	settings.MaxDecodedVideoMB = 75
	settings.MaxTotalImageMB = 20
	settings.MaxRewrittenBodyMB = 32
	settings.MaxWaitingBytesMB = 100
	settings.MaxTempStorageGB = 5
	settings.MaxRunningJobs = 16
	settings.FFmpegThreadsPerJob = 3
	settings.MaxJobSeconds = 180
	settings.StaleFileTTLMinutes = 30
	settings.RemoteURLEnabled = true
	settings.RemoteURLAllowlistEnabled = true
	settings.RemoteURLAllowedHosts = []string{"media.example.com"}
	settings.RemoteURLDownloadTimeoutSeconds = 42
	settings.RemoteURLMaxDownloads = 3

	cfg := BuildEngineConfig(
		video_preprocess_setting.Snapshot{Version: 7, Settings: settings},
		video_preprocess_setting.DeploymentConfig{
			FFmpegPath:  "/usr/bin/ffmpeg",
			FFprobePath: "/usr/bin/ffprobe",
			TempDir:     t.TempDir(),
		},
	)

	assert.Equal(t, int64(7), cfg.Version)
	assert.Equal(t, "/usr/bin/ffmpeg", cfg.Media.FFmpegPath)
	assert.Equal(t, "/usr/bin/ffprobe", cfg.Media.FFprobePath)
	assert.Equal(t, int64(75)<<20, cfg.Media.MaxDecodedVideoBytes)
	assert.Equal(t, int64(20)<<20, cfg.Media.MaxTotalImageBytes)
	assert.Equal(t, 82, cfg.Media.JPEGQuality)
	assert.Equal(t, 3, cfg.Media.FFmpegThreads)
	assert.Equal(t, float64(1800), cfg.Media.MaxDurationSeconds)

	assert.Equal(t, 60, cfg.Rewrite.MaxImagesPerRequest)
	assert.Equal(t, int64(20)<<20, cfg.Rewrite.MaxOutputImageBytes)
	assert.Equal(t, int64(32)<<20, cfg.Rewrite.MaxRewrittenBodyBytes)

	assert.Equal(t, 16, cfg.Admission.MaxRunningJobs)
	assert.Equal(t, int64(100)<<20, cfg.Admission.MaxWaitingBytes)
	assert.Equal(t, 180*time.Second, cfg.Admission.JobTimeout)
	assert.Equal(t, int64(5)<<30, cfg.Admission.TempStorageCapacity)
	assert.Equal(t, 30*time.Minute, cfg.StaleTTL)
	assert.True(t, cfg.RemoteURL.Enabled)
	assert.True(t, cfg.RemoteURL.AllowlistEnabled)
	assert.True(t, cfg.RemoteURL.AllowUnknownSize)
	assert.Equal(t, []string{"media.example.com"}, cfg.RemoteURL.AllowedHosts)
	assert.Equal(t, 42*time.Second, cfg.RemoteURL.DownloadTimeout)
	assert.Equal(t, 3, cfg.RemoteURL.MaxDownloads)
	settings.RemoteURLAllowedHosts[0] = "changed.example.com"
	assert.Equal(t, []string{"media.example.com"}, cfg.RemoteURL.AllowedHosts, "an in-flight request retains its host policy")

	require.NoError(t, cfg.Admission.Validate())
	require.NoError(t, cfg.Media.withDefaults().validate())
}

func TestRemoteVideosShareExistingFramePipelineAndCleanFiles(t *testing.T) {
	dataURL := fixtureVideo(t, "static")
	_, encoded, ok := strings.Cut(dataURL, ",")
	require.True(t, ok)
	video, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var requests atomic.Int32
	downloader := newRemoteVideoTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "signed=SECRET", r.URL.RawQuery)
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", fmt.Sprint(len(video)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(video)
		}
	}))
	cfg := testEngineConfig(t)
	cfg.RemoteURL.Enabled = true
	cfg.RemoteURL.downloader = &downloader
	p, err := NewProcessor(cfg)
	require.NoError(t, err)
	body := videoBody("kimi-k3", 1, dataURL, "https://video.example.test/video.mp4?signed=SECRET")
	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(body)})
	require.NoError(t, err)
	assert.Equal(t, int32(2), requests.Load(), "one HEAD and one GET")
	require.Len(t, result.Videos, 2)
	assert.Equal(t, "data", result.Videos[0].SourceType)
	assert.Equal(t, "remote", result.Videos[1].SourceType)
	assert.Equal(t, "video.example.test", result.Videos[1].SourceHost)
	assert.Equal(t, int64(len(video)), result.Videos[1].DownloadBytes)
	assert.Empty(t, result.Videos[1].DownloadErrorStage)
	assert.Equal(t, "video", result.OriginalModality)
	assert.Equal(t, "image", result.EffectiveModality)
	assert.Greater(t, result.ExtractedFrames, 0)
	assert.Contains(t, string(result.rewrittenBody), "data:image/jpeg;base64,")
	assert.NotContains(t, string(result.rewrittenBody), "video_url")
	assert.NotContains(t, string(result.rewrittenBody), "SECRET")
	logged, err := common.Marshal(result.Videos)
	require.NoError(t, err)
	assert.NotContains(t, string(logged), "SECRET")
	assert.NotContains(t, string(logged), "/video.mp4")
	entries, err := os.ReadDir(cfg.Media.TempRoot)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Zero(t, p.Snapshot().RunningJobs)
	assert.Zero(t, p.Snapshot().TempStorageBytes)

	const remote = "https://video.example.test/video.mp4?signed=SECRET"
	for _, size := range []int{1<<20 + 1, 6<<20 + 1} {
		longURL := remote + strings.Repeat("x", size-len(remote))
		_, err := p.Process(t.Context(), ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, longURL))})
		require.Error(t, err)
		assert.Equal(t, CodeInvalidDataURL, CodeOf(err))
		assert.Equal(t, "remote video URL is too long", PublicMessageForError(err))
		assert.Equal(t, int32(2), requests.Load(), "oversized URLs must not reach the network")
		assert.Zero(t, p.Snapshot().TempStorageBytes)
	}
	for _, tc := range []struct {
		format     types.RelayFormat
		body, jpeg string
	}{
		{types.RelayFormatOpenAIResponses,
			`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"KEEP"},{"type":"input_file","file_data":"DATA"}]},{"role":"user","content":[{"type":"input_video","video_url":{"url":"REMOTE"}}]}],"model":"kimi-k3"}`,
			`"image_url":"data:image/jpeg;base64,`},
		{types.RelayFormatClaude,
			`{"model":"kimi-k3","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"video/mp4","data":"BASE64"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"KEEP"}},{"type":"video","source":{"type":"url","url":"REMOTE"}}]}]}`,
			`"media_type":"image/jpeg"`},
		{types.RelayFormatGemini,
			`{"contents":[{"parts":[{"inline_data":{"data":"BASE64","mime_type":"video/mp4"}},{"fileData":{"mimeType":"image/png","fileUri":"KEEP"}},{"file_data":{"file_uri":"REMOTE","mime_type":"video/mp4"}}]}]}`,
			`"mimeType":"image/jpeg"`},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			cfg.Rewrite.MaxImagesPerRequest = 3
			cfg.IncludeTimestamps = false
			require.NoError(t, p.SetConfig(cfg))
			original := strings.NewReplacer("REMOTE", remote, "DATA", dataURL, "BASE64", encoded).Replace(tc.body)
			before := requests.Load()
			request := ProcessInput{Format: tc.format, Model: "kimi-k3", Body: []byte(original)}
			result, err := p.Process(t.Context(), request)
			require.NoError(t, err)
			assert.Equal(t, int32(2), requests.Load()-before)
			assert.Equal(t, 1, result.ExistingImages)
			assert.Equal(t, 2, result.ExtractedFrames)
			rewritten := string(result.RewrittenBody())
			assert.Equal(t, 2, strings.Count(rewritten, tc.jpeg))
			assert.Contains(t, rewritten, "KEEP")
			assert.NotContains(t, rewritten, "时间戳")
			assert.NotContains(t, rewritten, encoded)
			assert.NotContains(t, rewritten, "SECRET")
			assert.NotContains(t, rewritten, "video.example.test")
			assert.Zero(t, p.Snapshot().TempStorageBytes)

			cfg.Rewrite.MaxImagesPerRequest = 2
			require.NoError(t, p.SetConfig(cfg))
			_, err = p.Process(t.Context(), request)
			require.Error(t, err)
			assert.Equal(t, CodeImageLimitExceeded, CodeOf(err))
			assert.Equal(t, int32(2), requests.Load()-before, "no download on budget rejection")
		})
	}
}

func TestNativeVideoRequestGates(t *testing.T) {
	cfg := testEngineConfig(t)
	cfg.MaxVideosPerRequest = 1
	p, err := NewProcessor(cfg)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                      string
		format                    types.RelayFormat
		model, body, bypass, code string
	}{
		{"Responses plain input", types.RelayFormatOpenAIResponses, "", `{"model":"kimi-k3","input":"video_url","tools":[{"input_video":"ignored"}]}`, BypassReasonNoVideo, ""},
		{"fully escaped target", types.RelayFormatOpenAIResponses, "", `{"model":"\u006b\u0069\u006d\u0069\u002d\u006b\u0033","input":[]}`, BypassReasonNoVideo, ""},
		{"long model with escaped target prefix", types.RelayFormatClaude, "", `{"model":"\u006b\u0069\u006d\u0069\u002d\u006b\u0033` + strings.Repeat("x", 4096) + `","messages":[]}`, BypassReasonModelNotTarget, ""},
		{"Responses non-video file", types.RelayFormatOpenAIResponses, "", `{"model":"kimi-k3","input":[{"content":[{"type":"input_file","file_data":"data:application/pdf;base64,AAAA"}]}]}`, BypassReasonNoVideo, ""},
		{"Claude other model", types.RelayFormatClaude, "", `{"messages":[{"content":[{"type":"video","source":{"type":"url","url":"https://example.test"}}]}],"model":"other"}`, BypassReasonModelNotTarget, ""},
		{"Gemini model from URL", types.RelayFormatGemini, "other", `{"model":"kimi-k3","contents":[{"parts":[{"inlineData":{"mimeType":"video/mp4","data":"!"}}]}]}`, BypassReasonModelNotTarget, ""},
		{"Gemini audio and function data", types.RelayFormatGemini, "kimi-k3", `{"contents":[{"parts":[{"inlineData":{"mimeType":"audio/mp4","data":"AAAA"}},{"functionCall":{"args":{"inlineData":{"mimeType":"video/mp4"}}}}]}]}`, BypassReasonNoVideo, ""},
		{"Gemini conflicting sources", types.RelayFormatGemini, "kimi-k3", `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png"},"inline_data":{"mime_type":"video/mp4"}}]}]}`, "", CodeInvalidRequest},
		{"Gemini corrupt inline", types.RelayFormatGemini, "kimi-k3", `{"contents":[{"parts":[{"inlineData":{"mimeType":"video/mp4","data":"!!!!"}}]}]}`, "", CodeInvalidBase64},
		{"Gemini disabled remote", types.RelayFormatGemini, "kimi-k3", `{"contents":[{"parts":[{"fileData":{"mimeType":"video/mp4","fileUri":"https://example.test/download"}}]}]}`, "", CodeInvalidDataURL},
		{"Claude duplicate content", types.RelayFormatClaude, "", `{"model":"kimi-k3","messages":[{"content":[],"content":[]}]}`, "", CodeInvalidRequest},
		{"Claude invalid media type", types.RelayFormatClaude, "", `{"model":"kimi-k3","messages":[{"content":[{"type":"video","source":{"type":"base64","media_type":"image/jpeg","data":"AAAA"}}]}]}`, "", CodeUnsupportedFormat},
		{"Responses absent URL", types.RelayFormatOpenAIResponses, "", `{"model":"kimi-k3","input":[{"content":[{"type":"input_video"}]}]}`, "", CodeInvalidDataURL},
		{"Responses duplicate model", types.RelayFormatOpenAIResponses, "", `{"model":"other","model":"kimi-k3","input":[]}`, "", CodeInvalidRequest},
		{"Responses trailing JSON", types.RelayFormatOpenAIResponses, "", `{"model":"kimi-k3","input":[]}{}`, "", CodeInvalidRequest},
		{"Responses too many videos", types.RelayFormatOpenAIResponses, "", `{"model":"kimi-k3","input":[{"content":[{"type":"video_url","video_url":"x"},{"type":"input_video","url":"y"}]}]}`, "", CodeTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := p.Process(t.Context(), ProcessInput{Format: tc.format, Model: tc.model, Body: []byte(tc.body)})
			if tc.code != "" {
				require.Error(t, err)
				assert.Equal(t, tc.code, CodeOf(err))
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				assert.True(t, result.Bypassed)
				assert.Equal(t, tc.bypass, result.BypassReason)
			}
			assert.Zero(t, p.Snapshot().RunningJobs)
			assert.Zero(t, p.Snapshot().TempStorageBytes)
		})
	}
}

func TestRemotePolicyAndStorageRejectBeforeFetching(t *testing.T) {
	var requests atomic.Int32
	downloader := newRemoteVideoTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	for _, tc := range []struct {
		name     string
		enabled  bool
		capacity int64
		code     string
	}{
		{"disabled", false, 1 << 30, CodeInvalidDataURL},
		{"short URL still reserves full media allowance", true, 121 << 20, CodeStorageExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testEngineConfig(t)
			cfg.RemoteURL.Enabled = tc.enabled
			cfg.RemoteURL.downloader = &downloader
			cfg.Admission.TempStorageCapacity = tc.capacity
			cfg.Media.MaxDecodedVideoBytes = 100 << 20
			cfg.Rewrite.MaxOutputImageBytes = 20 << 20
			cfg.Rewrite.MaxRewrittenBodyBytes = 100 << 20
			p, err := NewProcessor(cfg)
			require.NoError(t, err)
			_, err = p.Process(context.Background(), ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, "https://video.example.test/a.mp4"))})
			require.Error(t, err)
			assert.Equal(t, tc.code, CodeOf(err))
			assert.Zero(t, requests.Load())
			assert.Zero(t, p.Snapshot().RunningJobs)
			entries, err := os.ReadDir(cfg.Media.TempRoot)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestRemoteDownloadCancellationClosesOriginAndReleasesResources(t *testing.T) {
	started, originCanceled := make(chan struct{}), make(chan struct{})
	downloader := newRemoteVideoTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1024")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write([]byte("partial-video"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(originCanceled)
	}))
	cfg := testEngineConfig(t)
	cfg.RemoteURL.Enabled = true
	cfg.RemoteURL.downloader = &downloader
	p, err := NewProcessor(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.Process(ctx, ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, "https://video.example.test/video.mp4"))})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not start")
	}
	cancel()
	select {
	case err := <-done:
		assert.Equal(t, CodeProcessingCanceled, CodeOf(err))
	case <-time.After(5 * time.Second):
		t.Fatal("request did not cancel")
	}
	select {
	case <-originCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("origin connection was not canceled")
	}
	entries, err := os.ReadDir(cfg.Media.TempRoot)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Zero(t, p.Snapshot().RunningJobs)
	assert.Zero(t, p.Snapshot().TempStorageBytes)
	release, err := p.acquireDownload(context.Background(), 1)
	require.NoError(t, err, "canceled request releases its download slot")
	release()
}

// TestProcessorBypassesDisabledSwitch: a video request under a disabled
// config bypasses with the disabled reason. The queue counters prove the
// bypass never admits.
func TestProcessorBypassesDisabledSwitch(t *testing.T) {
	cfg := testEngineConfig(t)
	cfg.Enabled = false
	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	body := videoBody("kimi-k3", 0, "data:video/mp4;base64,QUFB")
	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(body)})
	require.NoError(t, err)
	assert.True(t, result.Bypassed)
	assert.Equal(t, BypassReasonDisabled, result.BypassReason)
	assert.Empty(t, result.OriginalModality, "a disabled bypass never reads the body")
	assert.False(t, result.Installed)
	assert.Equal(t, 0, p.Snapshot().RunningJobs)
	assert.Equal(t, 0, p.Snapshot().WaitingJobs)
}

// TestProcessorBypassesNonTargetModel: a video request whose model is not in
// target_models bypasses with the model reason, without entering the queue.
func TestProcessorBypassesNonTargetModel(t *testing.T) {
	cfg := testEngineConfig(t)
	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	body := videoBody("gpt-4o", 0, "data:video/mp4;base64,QUFB")
	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "gpt-4o", Body: []byte(body)})
	require.NoError(t, err)
	assert.True(t, result.Bypassed)
	assert.Equal(t, BypassReasonModelNotTarget, result.BypassReason)
	assert.Empty(t, result.OriginalModality)
	assert.Equal(t, 0, p.Snapshot().RunningJobs)
	assert.Equal(t, 0, p.Snapshot().WaitingJobs)
}

// TestProcessorBypassesTextRequest: a text-only request bypasses with the
// no-video reason, reports the observed modality and leaves an installed
// BodyStorage byte-identical and replayable.
func TestProcessorBypassesTextRequest(t *testing.T) {
	p, err := NewProcessor(testEngineConfig(t))
	require.NoError(t, err)

	body := `{"model":"kimi-k3","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(w)
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	ginCtx.Set(common.KeyBodyStorage, storage)

	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Ctx: ginCtx})
	require.NoError(t, err)
	assert.True(t, result.Bypassed)
	assert.Equal(t, BypassReasonNoVideo, result.BypassReason)
	assert.Equal(t, "text", result.OriginalModality)
	assert.Equal(t, "text", result.EffectiveModality)
	assert.False(t, result.Installed)

	// The storage must still replay the original body, byte for byte.
	replayed, err := storage.Bytes()
	require.NoError(t, err)
	assert.Equal(t, body, string(replayed))
	storage.Close()
}

// TestProcessorBypassesImageRequest: an image-only request bypasses the same
// way as text, keeping its BodyStorage unchanged and replayable.
func TestProcessorBypassesImageRequest(t *testing.T) {
	p, err := NewProcessor(testEngineConfig(t))
	require.NoError(t, err)

	body := `{"model":"kimi-k3","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}}]}]}`

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(w)
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	ginCtx.Set(common.KeyBodyStorage, storage)

	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Ctx: ginCtx})
	require.NoError(t, err)
	assert.True(t, result.Bypassed)
	assert.Equal(t, BypassReasonNoVideo, result.BypassReason)
	assert.Equal(t, "image", result.OriginalModality)
	assert.Equal(t, "image", result.EffectiveModality)
	assert.False(t, result.Installed)

	replayed, err := storage.Bytes()
	require.NoError(t, err)
	assert.Equal(t, body, string(replayed))
	storage.Close()
}

// TestProcessorStillErrorsOnInvalidJSON: a structurally broken request is a
// real error, never a bypass.
func TestProcessorStillErrorsOnInvalidJSON(t *testing.T) {
	p, err := NewProcessor(testEngineConfig(t))
	require.NoError(t, err)

	_, err = p.Process(context.Background(), ProcessInput{
		UserID: 1, Model: "kimi-k3", Body: []byte(`{"model":"kimi-k3","messages":[`),
	})
	require.Error(t, err)
	assert.NotEqual(t, "", CodeOf(err))
	assert.False(t, strings.Contains(err.Error(), "bypass"))
}

// TestProcessorPreservesStorageReadError: a BodyStorage that fails to read
// surfaces the real cause (a closed storage reports ErrStorageClosed), not a
// fabricated "request body is empty".
func TestProcessorPreservesStorageReadError(t *testing.T) {
	p, err := NewProcessor(testEngineConfig(t))
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(w)
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"kimi-k3"}`))
	storage, err := common.CreateBodyStorage([]byte(`{"model":"kimi-k3"}`))
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	ginCtx.Set(common.KeyBodyStorage, storage)

	_, err = p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Ctx: ginCtx})
	require.Error(t, err)
	assert.ErrorIs(t, err, common.ErrStorageClosed)
	assert.Equal(t, CodeInvalidRequest, CodeOf(err))
	assert.Equal(t, 0, p.Snapshot().RunningJobs)
}

// TestProcessorEmptyBodyStillErrors keeps the empty-body contract on the new
// resolveBody path: an explicit zero-length body is an error, not a bypass.
func TestProcessorEmptyBodyStillErrors(t *testing.T) {
	p, err := NewProcessor(testEngineConfig(t))
	require.NoError(t, err)

	_, err = p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: nil})
	require.Error(t, err)
	assert.Equal(t, CodeInvalidRequest, CodeOf(err))
}

// TestProcessorBypassConfigFromSettings locks the config adapter's gate
// mapping: Enabled and TargetModels flow from the settings document, and the
// slice is a private copy — mutating the config never reaches the settings.
func TestProcessorBypassConfigFromSettings(t *testing.T) {
	settings := video_preprocess_setting.DefaultSettings()
	settings.Enabled = true
	settings.TargetModels = []string{"kimi-k3", "video-pro"}
	cfg := BuildEngineConfig(
		video_preprocess_setting.Snapshot{Version: 3, Settings: settings},
		video_preprocess_setting.DeploymentConfig{TempDir: t.TempDir()},
	)

	assert.True(t, cfg.Enabled)
	assert.True(t, cfg.IsTargetModel("kimi-k3"))
	assert.True(t, cfg.IsTargetModel("video-pro"))
	assert.False(t, cfg.IsTargetModel("gpt-4o"))
	assert.False(t, cfg.IsTargetModel(""))

	// The slice is a copy: mutating it must not touch the settings document.
	cfg.TargetModels[0] = "mutated"
	assert.Equal(t, "kimi-k3", settings.TargetModels[0])

	// A disabled snapshot maps to a disabled config.
	settings.Enabled = false
	disabled := BuildEngineConfig(
		video_preprocess_setting.Snapshot{Version: 4, Settings: settings},
		video_preprocess_setting.DeploymentConfig{TempDir: t.TempDir()},
	)
	assert.False(t, disabled.Enabled)
}

func TestProcessorEndToEndRealVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}

	tempDir := t.TempDir()
	videoPath := filepath.Join(tempDir, "test.mp4")
	cmd := exec.Command("ffmpeg",
		"-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=10",
		"-threads", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", videoPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to generate test video: %v: %s", err, out)
	}
	videoBytes, err := os.ReadFile(videoPath)
	require.NoError(t, err)
	dataURL := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(videoBytes)

	cfg := testEngineConfig(t)
	cfg.Media.TempRoot = t.TempDir()
	cfg.Media.MinFramesPerVideo = 2
	cfg.Media.MaxFramesPerRequest = 8
	cfg.Rewrite.MaxImagesPerRequest = 8
	cfg.DefaultMaxFrames = 4
	cfg.Rewrite.MaxRequestBytes = 10 << 20

	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	body := videoBody("kimi-k3", 2, dataURL, dataURL)
	result, err := p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(body)})
	require.NoError(t, err)
	defer result.Cleanup()

	// The rewrite must turn the video request into an image request the AI
	// Router detector recognizes, with the existing images preserved.
	assert.Equal(t, "video", result.OriginalModality)
	assert.Equal(t, "image", result.EffectiveModality)
	assert.Equal(t, 2, result.VideoCount)
	assert.Equal(t, 2, result.ExistingImages)
	assert.Greater(t, result.ExtractedFrames, 0)
	assert.False(t, strings.Contains(string(result.RewrittenBody()), "video_url"), "original video data must be gone")
	assert.True(t, result.ExtractedFrames+result.ExistingImages <= cfg.Rewrite.MaxImagesPerRequest)

	detected, err := ai_router.DetectRequest("/v1/chat/completions", strings.NewReader(string(result.RewrittenBody())))
	require.NoError(t, err)
	assert.Equal(t, ai_router.ModalityImage, detected.Modality)

	original, err := ai_router.DetectRequest("/v1/chat/completions", strings.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, ai_router.ModalityVideo, original.Modality)

	// Cleanup must remove the workspaces; the result reports nothing about
	// their paths.
	result.Cleanup()
	assert.Empty(t, result.workspaces)

	// Queue counters must be back to zero after the request ended.
	snapshot := p.Snapshot()
	assert.Equal(t, 0, snapshot.RunningJobs)
	assert.Equal(t, 0, snapshot.WaitingJobs)
	assert.Equal(t, int64(0), snapshot.TempStorageBytes, "no workspace may outlive the request")
	assert.Equal(t, 0, snapshot.ActiveFFmpeg)
}

func TestProcessorRejectsBudgetShortfall(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}

	tempDir := t.TempDir()
	videoPath := filepath.Join(tempDir, "test.mp4")
	cmd := exec.Command("ffmpeg", "-f", "lavfi", "-i", "testsrc2=duration=1:size=320x240:rate=10",
		"-threads", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", videoPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to generate test video: %v: %s", err, out)
	}
	videoBytes, err := os.ReadFile(videoPath)
	require.NoError(t, err)
	dataURL := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(videoBytes)

	cfg := testEngineConfig(t)
	cfg.Media.MinFramesPerVideo = 2
	// Two videos need 2*2 = 4 images; only 3 slots remain after the 2 existing
	// images occupy the 5-image request budget.
	cfg.Rewrite.MaxImagesPerRequest = 5
	cfg.Media.MaxFramesPerRequest = 5

	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	body := videoBody("kimi-k3", 2, dataURL, dataURL)
	_, err = p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(body)})
	require.Error(t, err)
	assert.Equal(t, CodeImageLimitExceeded, CodeOf(err))

	// Nothing leaked: all slots are free again.
	snapshot := p.Snapshot()
	assert.Equal(t, 0, snapshot.RunningJobs)
	assert.Equal(t, 0, snapshot.WaitingJobs)
}

func TestProcessorQueueRejectionCountsAsAdmission(t *testing.T) {
	cfg := testEngineConfig(t)
	// A queue that accepts no waiting requests: the second concurrent request
	// is rejected with the admission code the middleware maps to 429.
	cfg.Admission.MaxRunningJobs = 1
	cfg.Admission.MaxWaitingJobs = 0
	cfg.Admission.MaxWaitingPerUser = 0

	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	url := "data:video/mp4;base64,QUFBQUlHWjBhWEJwY201bGNpNTb7"

	// Occupy the only slot without ffmpeg present, so the job stalls until the
	// test releases it.
	parked := make(chan struct{})
	release := make(chan struct{})
	go func() {
		lease, acquireErr := p.queue.Acquire(context.Background(), AcquireRequest{RequestID: "occupy", UserID: 9}, nil)
		require.NoError(t, acquireErr)
		close(parked)
		<-release
		p.queue.Release(lease, nil)
	}()
	<-parked

	_, err = p.Process(context.Background(), ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, url))})
	require.Error(t, err)
	assert.Equal(t, CodeQueueFull, CodeOf(err))
	assert.Equal(t, 429, HTTPStatusForError(err))

	close(release)
}

// testEngineConfig returns a valid EngineConfig whose paths point at temp
// directories. Media work fails fast without ffmpeg, which the tests either
// skip or rely on.
func testEngineConfig(t *testing.T) EngineConfig {
	t.Helper()
	settings := video_preprocess_setting.DefaultSettings()
	settings.Enabled = true
	settings.MaxVideosPerRequest = 4
	cfg := BuildEngineConfig(
		video_preprocess_setting.Snapshot{Version: 1, Settings: settings},
		video_preprocess_setting.DeploymentConfig{TempDir: t.TempDir()},
	)
	cfg.Media.TempRoot = t.TempDir()
	cfg.Media.MinFramesPerVideo = 1
	cfg.Media.MaxFramesPerRequest = 60
	cfg.Rewrite.MaxImagesPerRequest = 60
	cfg.Rewrite.MaxRequestBytes = 32 << 20
	return cfg
}

// TestProcessorInstallsBodyStorageOnGinContext runs the whole pipeline through
// a gin request: the rewritten body must be installed as a replayable
// BodyStorage, the detector must see an image request through the installed
// storage, and the original body must be gone (no video_url anywhere).
func TestProcessorInstallsBodyStorageOnGinContext(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}

	tempDir := t.TempDir()
	videoPath := filepath.Join(tempDir, "test.mp4")
	cmd := exec.Command("ffmpeg", "-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=10",
		"-threads", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", videoPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to generate test video: %v: %s", err, out)
	}
	videoBytes, err := os.ReadFile(videoPath)
	require.NoError(t, err)
	dataURL := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(videoBytes)

	cfg := testEngineConfig(t)
	cfg.Media.MinFramesPerVideo = 1
	cfg.Media.MaxFramesPerRequest = 4
	cfg.Rewrite.MaxImagesPerRequest = 4
	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	body := videoBody("kimi-k3", 0, dataURL)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(w)
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	ginCtx.Request.Header.Set("Content-Type", "application/json")
	// Materialize the original storage the middleware would have installed.
	original, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	ginCtx.Set(common.KeyBodyStorage, original)

	result, err := p.Process(context.Background(), ProcessInput{
		UserID: 7, Model: "kimi-k3", Ctx: ginCtx,
	})
	require.NoError(t, err)
	defer result.Cleanup()

	assert.True(t, result.Installed, "the rewritten body must be installed on the gin context")

	// The installed storage replays as the rewritten image request.
	installed, err := common.GetBodyStorage(ginCtx)
	require.NoError(t, err)
	installedBody, err := installed.Bytes()
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(installedBody), "video_url"))
	detected, err := ai_router.DetectRequest("/v1/chat/completions", strings.NewReader(string(installedBody)))
	require.NoError(t, err)
	assert.Equal(t, ai_router.ModalityImage, detected.Modality)
	assert.Equal(t, int64(len(installedBody)), installed.Size())

	installed.Close()
	common.CleanupBodyStorage(ginCtx)
}

// TestProcessorRejectsCorruptVideo feeds a data URL whose payload sniffs as a
// container but probes as garbage: the whole request fails with a media code,
// and neither the queue nor the temp storage leaks anything.
func TestProcessorRejectsCorruptVideo(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}
	cfg := testEngineConfig(t)
	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	// "ftyp" header keeps the sniff happy; the rest is not a real movie.
	body := videoBody("kimi-k3", 0, "data:video/mp4;base64,"+base64.StdEncoding.EncodeToString([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")))

	_, err = p.Process(context.Background(), ProcessInput{UserID: 3, Model: "kimi-k3", Body: []byte(body)})
	require.Error(t, err)
	assert.Equal(t, CodeUnsupportedFormat, CodeOf(err))
	assert.Equal(t, 400, HTTPStatusForError(err))
	assert.Equal(t, 0, p.Snapshot().RunningJobs)
	assert.Equal(t, int64(0), p.Snapshot().TempStorageBytes)
}

// TestProcessorCancelDuringQueueWait cancels the request context while the
// request is parked in the queue: the failure must classify as canceled and
// leave no counters behind.
func TestProcessorCancelDuringQueueWait(t *testing.T) {
	cfg := testEngineConfig(t)
	cfg.Admission.MaxRunningJobs = 1
	cfg.Admission.MaxWaitingJobs = 8
	cfg.Admission.MaxWaitingPerUser = 8
	p, err := NewProcessor(cfg)
	require.NoError(t, err)

	// Occupy the only running slot directly so the processor's request queues.
	occupier := acquireOK(t, context.Background(), p.queue, AcquireRequest{RequestID: "occupy", UserID: 42})
	defer func() { p.queue.Release(occupier, nil) }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		body := videoBody("kimi-k3", 0, "data:video/mp4;base64,QUFB")
		_, err := p.Process(ctx, ProcessInput{UserID: 1, Model: "kimi-k3", Body: []byte(body)})
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	err = <-done
	require.Error(t, err)
	assert.Equal(t, CodeProcessingCanceled, CodeOf(err))
	assert.Equal(t, 0, p.Snapshot().WaitingJobs)
	assert.Equal(t, 1, p.Snapshot().RunningJobs, "only the test's occupier holds a slot")
	p.queue.Release(occupier, nil)
	assert.Equal(t, 0, p.Snapshot().RunningJobs)
}

func TestProcessorCompletionRecordsAreAsyncAndPrivate(t *testing.T) {
	cfg := testEngineConfig(t)
	cfg.Admission.MaxRunningJobs = 1
	cfg.Admission.MaxRunningPerUser = 1
	cfg.Admission.MaxWaitingJobs = 0
	cfg.Admission.MaxWaitingPerUser = 0
	p, err := NewProcessor(cfg)
	require.NoError(t, err)
	entered := make(chan struct{})
	unblock := make(chan struct{})
	rows := make(chan *model.VideoPreprocessLog, 16)
	writer := newCompletionWriter(16, func(ctx context.Context, entry *model.VideoPreprocessLog) error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-unblock:
		case <-ctx.Done():
			return ctx.Err()
		}
		rows <- entry
		return nil
	})
	p.completions.Store(writer)
	t.Cleanup(func() {
		p.completions.Store(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, writer.close(ctx))
	})
	// The sink is deliberately blocked. The client must finish independently.
	done := make(chan error, 1)
	go func() {
		_, err := p.Process(context.Background(), ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, "https://private.invalid/prompt"))})
		done <- err
	}()
	select {
	case err := <-done:
		require.Equal(t, CodeInvalidDataURL, CodeOf(err))
	case <-time.After(time.Second):
		t.Fatal("customer request blocked on telemetry persistence")
	}
	<-entered
	close(unblock)
	url := fixtureVideo(t, "static")
	body := videoBody("kimi-k3", 1, url, url)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	c.Set(common.RequestIdKey, "video-completion-request-id")
	result, err := p.Process(context.Background(), ProcessInput{UserID: 88, Model: "kimi-k3", Ctx: c})
	require.NoError(t, err)
	common.CleanupBodyStorage(c)
	assert.Equal(t, 2, result.VideoCount)
	lease := acquireOK(t, context.Background(), p.queue, AcquireRequest{UserID: 99})
	_, err = p.Process(context.Background(), ProcessInput{UserID: 88, Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, url))})
	require.Equal(t, CodeQueueFull, CodeOf(err))
	p.queue.Release(lease, nil)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.Process(canceled, ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, url))})
	require.Equal(t, CodeProcessingCanceled, CodeOf(err))
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	_, err = p.Process(expired, ProcessInput{Model: "kimi-k3", Body: []byte(videoBody("kimi-k3", 0, url))})
	require.Equal(t, CodeProcessingTimeout, CodeOf(err))
	_, err = p.Process(context.Background(), ProcessInput{Model: "kimi-k3", Body: []byte(`{"messages":[{"content":"text bypass"}]}`)})
	require.NoError(t, err)
	ctx, finish := context.WithTimeout(context.Background(), 3*time.Second)
	defer finish()
	require.NoError(t, writer.close(ctx))
	require.Len(t, rows, 5, "exactly one completion for each detected video, including terminal failures; no text log")
	expected := []string{"failed", "succeeded", "rejected", "canceled", "timed_out"}
	for i := range 5 {
		entry := <-rows
		assert.Equal(t, expected[i], entry.Status)
		assert.Equal(t, "kimi-k3", entry.Model)
		serialized, err := common.Marshal(entry)
		require.NoError(t, err)
		assert.NotContains(t, string(serialized), "base64")
		assert.NotContains(t, string(serialized), "private.invalid")
		assert.NotContains(t, string(serialized), "before")
		assert.NotContains(t, string(serialized), cfg.Media.TempRoot)
		if entry.Status == "succeeded" {
			assert.Equal(t, "video-completion-request-id", entry.RequestId)
			assert.Equal(t, 88, entry.UserId)
			assert.Equal(t, result.ExtractedFrames, entry.ExtractedFrames)
			require.Len(t, entry.Videos, 2)
			assert.Equal(t, "h264", entry.Codec)
			assert.EqualValues(t, len(body), entry.OriginalBodyBytes)
			assert.Positive(t, entry.DecodedVideoBytes)
			assert.Positive(t, entry.OutputImageBytes)
			assert.Positive(t, entry.AnalyzeMS)
			assert.GreaterOrEqual(t, entry.TotalMS, entry.AnalyzeMS+entry.ExportMS)
		}
	}
	assert.Zero(t, writer.dropped.Load())
	assert.Equal(t, [3]int64{5, 5, 5}, p.recentThroughput())
}
