package video_preprocess

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/ai_router"

	"github.com/gin-gonic/gin"
)

// processorVersion identifies the sampler integration that produced a
// rewritten request. It is reported in the ProcessResult so a later
// persistence phase can attribute an outcome to the code that produced it.
const processorVersion = "adaptive-v1"

// Processor is the request-level entry point the future middleware calls. It
// owns the whole pipeline — one settings snapshot, admission, per-video media
// processing, rewriting and BodyStorage installation — and hides the media
// engine details from its callers.
//
// One Processor exists per process. It is safe for concurrent use.
type Processor struct {
	// cfg is the config generation every request of this processor runs
	// under. NewProcessor installs the construction snapshot; SetConfig
	// publishes a new one. Reading it atomically means a request captures one
	// consistent contract at entry even while an administrator saves new
	// settings mid-flight.
	cfg atomic.Pointer[EngineConfig]

	queue           *Queue
	completions     atomic.Pointer[completionWriter]
	completed       completionMetrics
	configAppliedAt atomic.Int64

	// activeFFmpeg is the media layer's real-time subprocess gauge, merged
	// into the queue's runtime snapshot.
	activeFFmpeg  atomic.Int64
	activeFFprobe atomic.Int64

	resourceMu           sync.Mutex
	reservedStorageBytes int64
	downloadMu           sync.Mutex
	activeDownloads      int
	downloadJobs         atomic.Int64 // waiting for a slot or actively downloading
	downloadChanged      chan struct{}
}

// NewProcessor builds the process-wide processor from the current settings.
// Call SetConfig to publish a new settings generation; a running task keeps
// the limits it was admitted with.
func NewProcessor(cfg EngineConfig) (*Processor, error) {
	cfg.Media = cfg.Media.withDefaults()
	queue, err := NewQueue(cfg.Admission)
	if err != nil {
		return nil, err
	}
	p := &Processor{queue: queue}
	p.cfg.Store(&cfg)
	p.configAppliedAt.Store(time.Now().Unix())
	return p, nil
}

// SetConfig publishes a new settings generation to the queue with the queue's
// asymmetric resize semantics: growth opens slots immediately, shrink never
// kills a running task.
func (p *Processor) SetConfig(cfg EngineConfig) error {
	cfg.Media = cfg.Media.withDefaults()
	if err := p.queue.SetLimits(cfg.Admission); err != nil {
		return err
	}
	if p.config().Version != cfg.Version {
		p.configAppliedAt.Store(time.Now().Unix())
	}
	p.cfg.Store(&cfg)
	return nil
}

// config returns the config generation requests run under.
func (p *Processor) config() EngineConfig {
	return *p.cfg.Load()
}

// Snapshot returns the merged runtime snapshot of queue and media layer.
func (p *Processor) Snapshot() RuntimeSnapshot {
	snapshot := p.queue.Snapshot()
	snapshot.TempStorageBytes = p.actualTempBytes(p.config().Media.TempRoot)
	snapshot.ActiveFFmpeg = int(p.activeFFmpeg.Load())
	snapshot.ActiveMediaProcesses = snapshot.ActiveFFmpeg + int(p.activeFFprobe.Load())
	return snapshot
}

func (p *Processor) Enabled() bool { return p.config().Enabled }

// ProcessInput is everything one request hands to the processor. Either a Gin
// context (the middleware path) or an explicit body (tests and callers without
// HTTP plumbing) may be supplied; with both set, the Gin context wins.
type ProcessInput struct {
	// UserID is the requesting user for admission fairness.
	UserID int
	// Format defaults to Chat Completions for existing direct callers.
	Format types.RelayFormat
	// Model is supplied by Chat inspection or the Gemini URL. Responses
	// and Claude read it alongside their content in the streaming scan.
	Model string

	// Ctx is the gin context whose body storage carries the request. When nil,
	// Body is processed without any HTTP side effects (no BodyStorage install).
	Ctx        *gin.Context
	Body       []byte
	Inspection *ai_router.ChatInspection
}

// Bypass reasons carried by a bypassed ProcessResult. They are part of the
// middleware contract: the caller logs or counts them and routes the original
// request unchanged.
const (
	// BypassReasonDisabled means the subsystem's master switch is off.
	BypassReasonDisabled = "video_preprocessing_disabled"
	// BypassReasonModelNotTarget means the request's model is not in
	// target_models.
	BypassReasonModelNotTarget = "model_not_target"
	// BypassReasonNoVideo means the request carries no video_url part.
	BypassReasonNoVideo = "no_video_content"
)

// ProcessResult reports what one Process call did. The middleware publishes
// it as request context metadata; nothing in it carries media, Base64, prompt
// text or temporary paths.
//
// The contract by outcome:
//
//   - processed (Bypassed=false): the request carried video and was rewritten.
//     OriginalModality is "video", EffectiveModality is "image" and the
//     rewritten body was installed on the gin context when one was supplied.
//   - bypassed (Bypassed=true): the request did not need video preprocessing —
//     the switch is off, the model is not a target, or it carries no
//     video_url part. No queue slot was taken, no media was read, no
//     BodyStorage was installed and the original body stays replayable.
//     OriginalModality and EffectiveModality report what was observed, never
//     an assumed rewrite.
//   - error: a real failure — invalid JSON, an unreadable body, a media or
//     budget rejection. Malformed video input is an error, never a bypass.
type ProcessResult struct {
	// Bypassed reports whether the request was left untouched because video
	// preprocessing did not apply to it. Exactly one of Bypassed or a
	// successful rewrite holds; a bypass never co-occurs with an install.
	Bypassed bool
	// BypassReason is one of the BypassReason* constants when Bypassed is
	// true, and empty otherwise.
	BypassReason string

	// OriginalModality is what the request was before preprocessing: "video"
	// when videos were found, "image" for image-only requests and "text"
	// otherwise. Empty on the bypass-before-scan paths (disabled switch,
	// non-target model) where the body was deliberately not read.
	OriginalModality string
	// EffectiveModality is what the AI Router must route on: "image" after a
	// successful rewrite, otherwise the original modality.
	EffectiveModality string

	// VideoCount, ExistingImages and ExtractedFrames are request totals.
	VideoCount      int
	ExistingImages  int
	ExtractedFrames int

	// Stage timings in milliseconds.
	QueueMS           int64
	Videos            []model.VideoPreprocessMedia
	DecodedVideoBytes int64
	OutputImageBytes  int64
	AnalyzeMS         int64
	SelectMS          int64
	DecodeMS          int64
	ProbeMS           int64
	ExportMS          int64
	RewriteMS         int64
	TotalMS           int64

	// SamplerVersion identifies the sampling integration.
	SamplerVersion string

	// OriginalBodyBytes and RewrittenBodyBytes are the size effect of the
	// rewrite, including the removed video Base64.
	OriginalBodyBytes  int64
	RewrittenBodyBytes int64

	// Installed reports whether a new BodyStorage was installed on the Gin
	// context. When false, the rewritten body is only returned to the caller.
	Installed bool

	// rewritten body of the request; the caller owns it when not installed.
	rewrittenBody []byte

	// workspaces are the per-video retained results. Frames are encoded into
	// the rewritten body at handoff time, so Cleanup is safe on every path.
	workspaces []*ProcessVideoResult
	// Only completed files contribute to the queue gauge. An in-progress
	// write is covered by the request's separate disk reservation.
	retainedBytes int64
}

// Cleanup releases every temporary resource the result owns. It is idempotent.
func (r *ProcessResult) Cleanup() {
	if r == nil {
		return
	}
	for _, ws := range r.workspaces {
		_ = ws.Cleanup()
	}
	r.workspaces = nil
}

// RewrittenBody returns the rewritten request body. It is valid after a
// successful Process regardless of whether the body was installed.
func (r *ProcessResult) RewrittenBody() []byte { return r.rewrittenBody }

// Process runs the whole pipeline for one request:
//
//	gate -> scan -> admission -> probe all videos -> multi-video budget ->
//	export all videos -> rewrite -> install
//
// The gates come first: a disabled switch, a non-target model or a request
// without video content bypasses with Bypassed=true before any queue, media
// or BodyStorage work. Every failure path likewise leaves the request
// untouched: no new BodyStorage is installed, the original stays replayable,
// and every workspace created on the way is cleaned up before the error
// returns.
func (p *Processor) Process(ctx context.Context, input ProcessInput) (out *ProcessResult, processErr error) {
	start := time.Now()

	// One config generation per request: every stage below reads the same
	// contract even if an administrator saves new settings mid-request. The
	// generation is owned by the Processor (NewProcessor/SetConfig), so tests
	// and callers can inject exact limits.
	cfg := p.config()
	cfg.Media.processChanged = p.recordFFmpeg
	cfg.Media.probeChanged = func(delta int) { p.activeFFprobe.Add(int64(delta)) }

	// Gate 1: the master switch. The body is deliberately not read — a
	// disabled subsystem must cost a request nothing, not even a storage read.
	if !cfg.Enabled {
		return bypassResult(BypassReasonDisabled), nil
	}

	// Bypass before reading the body when the model is already known.
	modelInBody := input.Format == types.RelayFormatOpenAIResponses || input.Format == types.RelayFormatClaude
	if !modelInBody && !cfg.IsTargetModel(input.Model) {
		return bypassResult(BypassReasonModelNotTarget), nil
	}

	ginCtx := input.Ctx
	var storage common.BodyStorage
	var err error
	if ginCtx != nil {
		storage, err = common.GetBodyStorage(ginCtx)
	} else {
		storage, err = common.CreateBodyStorage(input.Body)
		if err == nil {
			defer storage.Close()
		}
	}
	input.Body = nil
	if err != nil {
		return nil, wrapError(CodeInvalidRequest, "failed to read request storage", err)
	}
	if storage.Size() == 0 {
		return nil, newError(CodeInvalidRequest, "request body is empty")
	}
	var layout *RequestLayout
	var videoCount, existingImages int
	modality := ai_router.ModalityText
	if input.Format == "" || input.Format == types.RelayFormatOpenAI {
		inspection := input.Inspection
		if inspection == nil {
			reader, err := storage.NewReader()
			if err != nil {
				return nil, wrapError(CodeInvalidRequest, "failed to inspect request", err)
			}
			observed, scanErr := ai_router.InspectChatRequestWithContext(ctx, reader)
			_ = reader.Close()
			// Keep counts observed before cancellation for the ordinary
			// completion record, without admitting an incomplete request.
			if scanErr != nil && timeoutOrCancel(ctx) == nil {
				return nil, wrapError(CodeInvalidRequest, "invalid chat request", scanErr)
			}
			inspection = &observed
		}
		videoCount, existingImages = inspection.VideoCount, inspection.ExistingImages
		modality = inspection.Demand.Modality
	} else {
		reader, err := storage.NewReader()
		if err != nil {
			return nil, wrapError(CodeInvalidRequest, "failed to inspect request", err)
		}
		var modelName string
		layout, modelName, err = scanVideoRequest(ctx, reader, int(storage.Size()), input.Format, cfg)
		_ = reader.Close()
		if err != nil || (modelInBody && modelName == "") {
			if ctxErr := timeoutOrCancel(ctx); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, newError(CodeInvalidRequest, "invalid video request")
		}
		if modelInBody {
			input.Model = modelName
			if !cfg.IsTargetModel(input.Model) {
				return bypassResult(BypassReasonModelNotTarget), nil
			}
		}
		videoCount, existingImages = len(layout.Videos), layout.ExistingImages
		if existingImages > 0 {
			modality = ai_router.ModalityImage
		}
	}
	if videoCount == 0 {
		if ctxErr := timeoutOrCancel(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		// A text or image-only request is not an error — it is exactly the
		// traffic video preprocessing must leave alone. The caller routes it
		// as usual; the BodyStorage keeps replaying the original body.
		return &ProcessResult{Bypassed: true, BypassReason: BypassReasonNoVideo, OriginalModality: string(modality), EffectiveModality: string(modality)}, nil
	}

	result := &ProcessResult{
		OriginalModality:  "video",
		EffectiveModality: "image",
		VideoCount:        videoCount,
		ExistingImages:    existingImages,
		SamplerVersion:    processorVersion,
		OriginalBodyBytes: storage.Size(),
	}

	defer func() {
		result.TotalMS = time.Since(start).Milliseconds()
		p.recordCompletion(cfg, input, result, processErr)
	}()

	if ctx != nil && ctx.Err() != nil {
		return nil, contextFailure(ctx.Err())
	}
	// Request-level input limits before queueing.
	if max := cfg.MaxVideosPerRequest; max > 0 && result.VideoCount > max {
		return nil, newError(CodeTooLarge,
			fmt.Sprintf("request carries %d videos, above the configured limit of %d",
				result.VideoCount, max))
	}
	if max := cfg.Rewrite.MaxRequestBytes; max > 0 && storage.Size() > max {
		return nil, newError(CodeTooLarge, "request body exceeds the configured video preprocessing limit")
	}

	if cfg.Rewrite.MaxImagesPerRequest-result.ExistingImages-cfg.ReserveImageSlots < result.VideoCount*cfg.Media.MinFramesPerVideo {
		return nil, newError(CodeImageLimitExceeded, "request does not leave the minimum image allowance for each video")
	}
	// If a large memory body can run immediately, keep its existing bytes.
	// Only parked bodies need to leave memory. Disk-backed bodies still move
	// into the private workspace so the general cache janitor cannot evict them.
	req := AcquireRequest{
		RequestID: requestIDOf(ginCtx),
		UserID:    input.UserID,
		Model:     input.Model,
		BodyBytes: storage.Size(),
	}
	if ginCtx != nil {
		ginCtx.Set(common.KeyRequestBody, nil)
		ginCtx.Request.Body = io.NopCloser(storage)
		ginCtx.Request.GetBody = storage.NewReader
	}
	needsDiskMove := storage.IsDisk()
	var prepare func(context.Context) error
	if needsDiskMove || storage.Size() >= videoBodyMemoryLimit {
		prepare = func(waitCtx context.Context) error {
			if err := p.spoolVideoBody(waitCtx, cfg, storage); err != nil {
				return err
			}
			needsDiskMove = false
			return nil
		}
	}
	queueStart := time.Now()
	lease, err := p.queue.acquirePrepared(ctx, req, storage, prepare)
	result.QueueMS = time.Since(queueStart).Milliseconds()
	if err != nil {
		return nil, err
	}

	// Execute owns the lease. Keep files and the disk reservation through
	// installation, and release them on every exit, including stage errors.
	var rewriteResult *RewriteResult
	var body admittedBody
	var file io.ReadCloser
	var releaseStorage func()
	cleanup := func() {
		if file != nil {
			_ = file.Close()
		}
		result.Cleanup()
		p.queue.tempStorageBytes.Add(-result.retainedBytes)
		if releaseStorage != nil {
			releaseStorage()
		}
	}
	execErr := p.queue.execute(ctx, lease, func(stageCtx context.Context, stage JobStage) error {
		switch stage {
		case JobStageDecoding:
			// Immediate disk admissions skipped waiting preparation. Move
			// their files under the job deadline and cleanup guarantee.
			if needsDiskMove {
				if err := p.spoolVideoBody(stageCtx, cfg, storage); err != nil {
					return err
				}
			}
			// Read an admitted spool by byte range. The original storage stays
			// replayable, including when decoding or installation fails.
			file, err = storage.NewReader()
			if err != nil {
				return wrapError(CodeStorageFailed, "failed to open admitted request", err)
			}
			source, ok := file.(io.ReaderAt)
			if !ok {
				data, err := storage.Bytes()
				if err != nil {
					return wrapError(CodeInvalidRequest, "failed to read admitted request", err)
				}
				if int64(len(data)) != storage.Size() {
					return newError(CodeInvalidRequest, "admitted request size changed")
				}
				source = bytes.NewReader(data)
				body.memory = data
			}
			body.SectionReader = io.NewSectionReader(source, 0, storage.Size())
			if layout == nil {
				layout, _, err = scanVideoRequest(stageCtx, body, int(body.Size()), types.RelayFormatOpenAI, cfg)
				if err != nil {
					return wrapError(CodeRewriteFailed, "invalid chat video layout", err)
				}
			}
			if int(body.Size()) != layout.bodyBytes || len(layout.Videos) != videoCount || layout.ExistingImages != existingImages {
				return newError(CodeInvalidRequest, "request media does not match admission scan")
			}
			// A remote URL's body size says nothing about its media size. Reserve
			// the full per-video download allowance before any network activity.
			var mediaReservation int64
			for _, part := range layout.Videos {
				if part.inlineMIME != "" || part.dataURL {
					mediaReservation += min(part.URLBytes, cfg.Media.MaxDecodedVideoBytes)
				} else {
					mediaReservation += cfg.Media.MaxDecodedVideoBytes
				}
			}
			releaseStorage, err = p.reserveStorage(stageCtx, cfg, mediaReservation+cfg.Rewrite.MaxOutputImageBytes+cfg.Rewrite.MaxRewrittenBodyBytes)
			return err
		case JobStageExporting:
			return p.processVideos(stageCtx, cfg, layout, body, result)
		case JobStageRewriting:
			rewriteStart := time.Now()
			rewrite, err := p.rewriteStage(stageCtx, cfg, layout, body.SectionReader, result)
			result.RewriteMS = time.Since(rewriteStart).Milliseconds()
			if err != nil {
				return err
			}
			rewriteResult = rewrite
			return nil
		case JobStageHandoff:
			// Install only after the complete rewrite has passed every check.
			if ginCtx != nil {
				if _, err := InstallRewrittenBody(ginCtx, rewriteResult.Body); err != nil {
					return err
				}
				result.Installed = true
			}
			result.rewrittenBody = rewriteResult.Body
			result.RewrittenBodyBytes = rewriteResult.RewrittenBodyBytes
			return nil
		default:
			// Per-video decode, probe, analysis and selection run inside
			// processVideos and record their own measured stage durations.
			return nil
		}
	}, cleanup)
	if execErr != nil {
		return nil, execErr
	}
	return result, nil
}

// bypassResult builds the result for a request video preprocessing did not
// apply to. The gates that skip the body scan (disabled switch, non-target
// model) use it: no modality is claimed because the body was not read.
func bypassResult(reason string) *ProcessResult {
	return &ProcessResult{Bypassed: true, BypassReason: reason}
}

// processVideos probes every video, allocates the multi-video frame budget and
// exports the frames. Any video failure aborts the whole request: partial
// results are cleaned up and never rewritten into a half-processed request.
func (p *Processor) processVideos(stageCtx context.Context, cfg EngineConfig, layout *RequestLayout, body admittedBody, result *ProcessResult) error {
	// Decode + probe pass. The decoded video stays in its workspace so the
	// export pass never re-decodes.
	result.workspaces = make([]*ProcessVideoResult, 0, len(layout.Videos))
	for _, part := range layout.Videos {
		video, err := videoFromPart(body, part, cfg.RemoteURL.Enabled)
		if err != nil {
			return err
		}
		// A non-nil slice enables hashing from the first input, even when
		// it is still empty. Single-video requests never need a digest.
		var priorVideos []*ProcessVideoResult
		if len(layout.Videos) > 1 {
			priorVideos = result.workspaces
		}
		vr, err := processVideoStage(stageCtx, ProcessVideoInput{Video: video}, Options{
			Limits: cfg.Media, AllowedMIMETypes: cfg.AllowedMIMETypes, RemoteURL: cfg.RemoteURL,
			acquireDownload: func(ctx context.Context) (func(), error) { return p.acquireDownload(ctx, cfg.RemoteURL.MaxDownloads) },
			priorVideos:     priorVideos,
		}, false)
		if vr != nil {
			result.DecodeMS += vr.DurationMillis.Decode
			result.ProbeMS += vr.DurationMillis.Probe
			result.DecodedVideoBytes += vr.DecodedBytes
			duration := min(vr.Metadata.DurationSeconds*1000, float64(math.MaxInt64-1024))
			result.Videos = append(result.Videos, model.VideoPreprocessMedia{
				Index: part.Index, DurationMS: int64(duration), Width: vr.Metadata.Width, Height: vr.Metadata.Height, Codec: vr.Metadata.VideoCodec, DecodedBytes: vr.DecodedBytes,
				SourceType: vr.SourceType, SourceHost: vr.Download.SourceHost, DownloadBytes: vr.Download.Bytes, DownloadMS: vr.Download.DurationMS, DownloadErrorStage: vr.Download.FailureStage,
			})
		}
		if err != nil {
			return err
		}

		result.workspaces = append(result.workspaces, vr)
		result.retainedBytes += vr.DecodedBytes
		p.queue.tempStorageBytes.Add(vr.DecodedBytes)
		// The analysis pass finishes before any selection. Its candidates
		// are read-only, while each occurrence gets its own frame budget.
		if vr.analysis != nil {
			continue
		}
		analyzeStart := time.Now()
		vr.limits.FFmpegThreads = p.decoderThreads(cfg.Media.FFmpegThreads)
		vr.analysis, err = analyzeVideo(stageCtx, vr, cfg.Analysis)
		result.AnalyzeMS += time.Since(analyzeStart).Milliseconds()
		if err != nil {
			return err
		}
	}
	// Multi-video frame budget over the whole request.
	inputs := make([]VideoBudgetInput, len(result.workspaces))
	for i, v := range result.workspaces {
		ceiling := cfg.DefaultMaxFrames
		if v.analysis.Complexity > 1.5 {
			ceiling = cfg.HighDetailMaxFrames
		}
		inputs[i] = VideoBudgetInput{VideoIndex: v.VideoIndex, DurationSeconds: v.Metadata.DurationSeconds, Complexity: v.analysis.Complexity, MaxFrames: ceiling}
	}
	available := cfg.Rewrite.MaxImagesPerRequest - result.ExistingImages - cfg.ReserveImageSlots
	budget, err := allocateFrameBudget(available, cfg.Media.MinFramesPerVideo, cfg.DefaultMaxFrames, inputs)
	if err != nil {
		return err
	}

	// Reserve JSON/Base64 overhead first. All videos share one output allowance;
	// no video can consume bytes reserved for its siblings' minimum coverage.
	preserved := body.Size()
	for _, part := range layout.Videos {
		preserved -= int64(part.length)
	}
	bodyAllowance := cfg.Rewrite.MaxRewrittenBodyBytes - preserved - int64(len(result.workspaces)*256+budget.TotalFrames*256)
	remainingBytes := min(cfg.Rewrite.MaxOutputImageBytes, bodyAllowance*3/4)
	if remainingBytes <= 0 {
		return newError(CodeOutputTooLarge, "request leaves no space for video frames")
	}
	remainingFrames := budget.TotalFrames
	fallbackCount := 0
	var frameBuffer image.RGBA
	for i, kept := range result.workspaces {
		frames := budget.Videos[i].Frames
		selectStart := time.Now()
		kept.selected, err = selectAdaptiveFrames(stageCtx, kept.analysis, kept.Metadata.DurationSeconds, frames, cfg.Media.MinFramesPerVideo, cfg.Analysis)
		if err != nil {
			return err
		}
		if len(kept.selected) == 0 {
			// A successfully decoded clip with no useful visual candidates (for
			// example an all-black leader) may use the stable coverage baseline.
			// Decoder errors, limits, cancellation and resource failures never reach
			// this fallback: they propagate before frame selection.
			kept.selected = selectUniformCandidates(kept.analysis.Candidates, kept.Metadata.DurationSeconds, frames)
			kept.samplerVersion = "uniform-v1"
			fallbackCount++
		} else {
			kept.samplerVersion = processorVersion
		}
		kept.analysis = nil // selected frames own their scores and exact PTS
		timestamps := make([]float64, 0, len(kept.selected))
		for _, candidate := range kept.selected {
			timestamps = append(timestamps, candidate.Timestamp)
		}
		result.SelectMS += time.Since(selectStart).Milliseconds()
		limits := kept.limits
		limits.FFmpegThreads = p.decoderThreads(cfg.Media.FFmpegThreads)
		limits.MaxTotalImageBytes = remainingBytes * int64(frames) / int64(remainingFrames)
		if limits.MaxTotalImageBytes <= 0 {
			return newError(CodeOutputTooLarge, "video output budget is exhausted")
		}
		// A downgraded result might leave quality on the table for a
		// later video with a larger allowance. Only reuse original exports.
		for j, previous := range result.workspaces[:i] {
			if previous.fullQuality && result.Videos[j].ImageBytes <= limits.MaxTotalImageBytes &&
				kept.sameInlineVideo(previous) && slices.Equal(kept.selected, previous.selected) {
				kept.Frames = previous.Frames
				break
			}
		}
		shared := len(kept.Frames) > 0
		if !shared {
			exportStart := time.Now()
			exportErr := exportJobWithTimestamps(stageCtx, limits, timestamps, kept, &frameBuffer)
			result.ExportMS += time.Since(exportStart).Milliseconds()
			if exportErr != nil {
				return exportErr
			}
		}
		// Only JPEGs are needed from here. Drop this source before the
		// next export, leaving the full disk reservation in place.
		if kept.workspace.remove("video.bin") == nil {
			result.retainedBytes -= kept.DecodedBytes
			p.queue.tempStorageBytes.Add(-kept.DecodedBytes)
		}
		for _, frame := range kept.Frames {
			remainingBytes -= frame.Bytes
			result.OutputImageBytes += frame.Bytes
			result.Videos[i].ImageBytes += frame.Bytes
		}
		remainingFrames -= frames
		result.ExtractedFrames += len(kept.Frames)
		// Logical output budgets count every occurrence. Only the first
		// writer owns the physical JPEG files until the atomic rewrite.
		if !shared {
			result.retainedBytes += result.Videos[i].ImageBytes
			p.queue.tempStorageBytes.Add(result.Videos[i].ImageBytes)
		}
		result.Videos[i].Frames = len(kept.Frames)
		result.Videos[i].SamplerVersion = kept.samplerVersion
	}
	if fallbackCount == len(result.workspaces) {
		result.SamplerVersion = "uniform-v1"
	} else if fallbackCount > 0 {
		result.SamplerVersion = "adaptive-v1+uniform-v1"
	}

	return nil
}

// rewriteStage adapts the exported frames into FrameSets and splices them into
// the request.
func (p *Processor) rewriteStage(stageCtx context.Context, cfg EngineConfig, layout *RequestLayout, body *io.SectionReader, result *ProcessResult) (*RewriteResult, error) {
	sets := make([]FrameSet, 0, len(result.workspaces))
	for _, ws := range result.workspaces {
		set := FrameSet{VideoIndex: ws.VideoIndex, Frames: make([]Frame, len(ws.Frames))}
		for i := range ws.Frames {
			frame := &ws.Frames[i]
			set.Frames[i] = Frame{
				Timestamp: time.Duration(frame.TimestampSeconds * float64(time.Second)),
				exported:  frame,
			}
		}
		sets = append(sets, set)
	}

	return rewriteFromReader(stageCtx, body, RewriteInput{
		Layout:            layout,
		Frames:            sets,
		IncludeTimestamps: cfg.IncludeTimestamps,
		Limits:            cfg.Rewrite,
	})
}

// requestIDOf reports the request id for admission metadata, or an empty
// string outside a gin request.
func requestIDOf(c *gin.Context) string {
	if c == nil {
		return ""
	}
	return c.GetString(common.RequestIdKey)
}

type admittedBody struct {
	*io.SectionReader
	memory []byte
}

// videoFromPart borrows unescaped memory and streams spooled or escaped
// inline data. Only a remote URL needs to be materialized as a string.
func videoFromPart(body admittedBody, part VideoPart, remoteEnabled bool) (VideoInput, error) {
	start := int64(part.payloadOffset)
	end := start + part.URLBytes + 2
	if part.URLBytes <= 0 || start <= int64(part.offset) || end > int64(part.offset+part.length) || end > body.Size() {
		return VideoInput{}, newError(CodeInvalidDataURL, fmt.Sprintf("video %d has no readable payload", part.Index))
	}
	video := VideoInput{Index: part.Index, inlineMIME: part.inlineMIME}
	if part.inlineMIME != "" || part.dataURL {
		if body.memory != nil {
			payload := body.memory[start+1 : end-1]
			if bytes.IndexByte(payload, '\\') < 0 {
				video.inline = payload
				return video, nil
			}
		}
		video.stream = io.NewSectionReader(body.SectionReader, start+1, part.URLBytes)
		return video, nil
	}
	if !remoteEnabled {
		// processVideoStage records the disabled remote source without
		// materializing a potentially very large untrusted URL.
		return video, nil
	}
	// Even fully escaped JSON uses at most six raw bytes per decoded
	// byte. Reject larger values before allocating the URL string.
	if part.URLBytes > 6*maxRemoteVideoURLBytes {
		return VideoInput{}, newError(CodeInvalidDataURL, "remote video URL is too long")
	}
	if err := common.DecodeJson(io.NewSectionReader(body, start, end-start), &video.URL); err != nil {
		return VideoInput{}, newError(CodeInvalidDataURL, "failed to read video URL")
	}
	return video, nil
}

// recordFFmpeg counts actual running FFmpeg subprocesses, including downgrade
// attempts, rather than the number of videos in a request.
func (p *Processor) recordFFmpeg(delta int) {
	p.queue.SetActiveFFmpeg(int(p.activeFFmpeg.Add(int64(delta))))
}
