package video_preprocess

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

// Options carries the caller's configuration and limits for one ProcessVideo
// call. The zero value is invalid; use MediaLimits{} and supply at least one
// VideoInput.
type Options struct {
	// Limits is the full set of safety, format, and export constraints.
	Limits MediaLimits

	// AllowedMIMETypes filters the video/* MIME types accepted from Data URLs.
	// When empty, all video/* types are accepted, but the container and codec
	// must still pass the MediaLimits allowlists.
	AllowedMIMETypes []string
	RemoteURL        RemoteURLConfig
	acquireDownload  func(context.Context) (func(), error)
}

// ProcessVideoInput is the top-level input for ProcessVideo.
type ProcessVideoInput struct {
	// Video is a Base64 Data URL or, when enabled, an HTTPS video URL.
	Video VideoInput

	// MaxFramesForThisVideo is the caller's remaining image budget for this
	// video only. When Options.Limits.MaxFramesPerRequest is zero, the budget
	// is allocated by duration alone.
	MaxFramesForThisVideo int
}

// ProcessVideoResult is the complete output of one ProcessVideo call.
type ProcessVideoResult struct {
	// VideoIndex echoes the caller's VideoInput.Index.
	VideoIndex   int
	DecodedBytes int64
	SourceType   string
	Download     RemoteDownloadResult

	// Metadata is the validated video metadata from ffprobe.
	Metadata VideoMetadata

	// Frames are the exported JPEG frames, in ascending timestamp order.
	Frames []ExportedFrame

	// DurationMillis records the time spent in each processing stage.
	DurationMillis struct {
		Decode int64
		Probe  int64
		Export int64
		Total  int64
	}

	// workspace is retained so the caller can clean up the request-scoped
	// directory. It is not exported because the Cleanup method is the only
	// stable contract.
	workspace      *workspace
	analysis       *VideoAnalysis
	selected       []FrameCandidate
	samplerVersion string

	// limits are the defaults-applied limits this result was produced with, so
	// a staged export can reuse the exact contract it was probed under.
	limits MediaLimits
}

// Cleanup removes all temporary files and directories created for this video.
// It is idempotent and safe to call concurrently.
func (r *ProcessVideoResult) Cleanup() error {
	if r == nil || r.workspace == nil {
		return nil
	}
	return r.workspace.Cleanup()
}

// ProcessVideo is the public entry point for the media engine. It acquires the
// video into a local file, probes it, generates uniform timestamps, exports JPEG
// frames, and returns ownership of the files to the caller.
//
// The caller must invoke result.Cleanup() when the frames are no longer needed,
// regardless of success, failure, cancellation or timeout.
func ProcessVideo(ctx context.Context, input ProcessVideoInput, opts Options) (*ProcessVideoResult, error) {
	result, err := processVideoStage(ctx, input, opts, true)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// processVideoStage runs the decode and probe halves of the pipeline. When
// export is true the whole one-shot flow is preserved for direct callers;
// otherwise the decoded file stays in the retained workspace so a later export
// does not have to re-decode, and the caller owns result.Cleanup on every path.
func processVideoStage(ctx context.Context, input ProcessVideoInput, opts Options, export bool) (*ProcessVideoResult, error) {
	start := time.Now()

	// Apply defaults and validate limits
	limits := opts.Limits.withDefaults()
	if err := limits.validate(); err != nil {
		return nil, err
	}

	// Create request-scoped workspace
	ws, err := newWorkspace(limits.TempRoot)
	if err != nil {
		return nil, err
	}

	result := &ProcessVideoResult{
		VideoIndex: input.Video.Index,
		workspace:  ws,
		limits:     limits,
	}

	// Ensure cleanup on early return. In the staged flow (export=false) the
	// result is handed back successfully with its workspace retained — the
	// caller owns Cleanup from the moment this function returns — so only the
	// one-shot flow auto-cleans on error paths after a successful handoff.
	var failedStage = true
	defer func() {
		if failedStage {
			_ = ws.Cleanup()
		}
	}()

	// Remote acquisition and Base64 decoding produce the same local input.
	// The original URL is never passed to a media subprocess.
	remote := input.Video.inlineMIME == "" && !strings.HasPrefix(input.Video.URL, "data:")
	var dataURL videoDataURL
	if !remote {
		result.SourceType = "data"
		var decodedSize int64
		if input.Video.inlineMIME != "" {
			dataURL, decodedSize, err = parseInlineVideo(input.Video.inlineMIME, input.Video.URL, opts.AllowedMIMETypes)
		} else {
			dataURL, decodedSize, err = parseVideoDataURL(input.Video.URL, opts.AllowedMIMETypes)
		}
		if err != nil {
			return result, err
		}
		if decodedSize > limits.MaxDecodedVideoBytes {
			return result, newError(CodeTooLarge, fmt.Sprintf("decoded video size %d exceeds limit %d", decodedSize, limits.MaxDecodedVideoBytes))
		}
	} else {
		result.SourceType = "remote"
		if !opts.RemoteURL.Enabled {
			result.Download.FailureStage = "url"
			return result, newError(CodeInvalidDataURL, "remote video URLs are disabled")
		}
	}

	// Stage 2: acquire video bytes into a temporary file.
	decodeStart := time.Now()
	videoFile, err := ws.create("video.bin")
	if err != nil {
		return result, err
	}
	defer videoFile.Close()
	if remote {
		// Queue wait and HEAD/Range/GET share a single download deadline.
		func() {
			downloadCtx, cancel := context.WithTimeout(ctx, opts.RemoteURL.DownloadTimeout)
			defer cancel()
			if opts.acquireDownload != nil {
				var release func()
				release, err = opts.acquireDownload(downloadCtx)
				if err != nil {
					result.Download.FailureStage = "download_queue"
					result.Download.DurationMS = time.Since(decodeStart).Milliseconds()
					return
				}
				defer release()
			}
			result.Download, err = downloadRemoteVideo(downloadCtx, input.Video.URL, videoFile, limits.MaxDecodedVideoBytes, opts.RemoteURL)
		}()
		result.DecodedBytes = result.Download.Bytes
	} else {
		result.DecodedBytes, err = decodeVideoDataURL(ctx, dataURL, videoFile, limits.MaxDecodedVideoBytes)
	}
	if closeErr := videoFile.Close(); closeErr != nil && err == nil {
		err = wrapError(CodeStorageFailed, "failed to close decoded video file", closeErr)
	}
	result.DurationMillis.Decode = time.Since(decodeStart).Milliseconds()
	if err != nil {
		return result, err
	}

	videoPath := ws.path("video.bin")

	// Sanity check: sniff container magic bytes
	head, err := readHead(videoPath, 4096)
	if err != nil {
		return result, wrapError(CodeDecodeFailed, "failed to read decoded video", err)
	}
	sniffed := sniffContainer(head)
	if sniffed == "" {
		return result, newError(CodeUnsupportedFormat, "decoded video has no recognizable container magic")
	}
	// Preserve existing explicitly configured custom Data URL MIME aliases;
	// known MIME families must match, and remote files require a known family.
	if expected := videoContainerForMIME(dataURL.mime); !remote && expected != "" && expected != sniffed {
		return result, newError(CodeUnsupportedFormat, "video MIME type contradicts its container")
	}
	if remote && len(opts.AllowedMIMETypes) > 0 {
		allowed := false
		for _, mime := range opts.AllowedMIMETypes {
			if sniffed == videoContainerForMIME(mime) {
				allowed = true
			}
		}
		if !allowed {
			return result, newError(CodeUnsupportedFormat, "downloaded video container is not enabled")
		}
	}

	// Stage 3: Probe with ffprobe
	probeStart := time.Now()
	probeCtx, probeCancel := context.WithTimeout(ctx, limits.ProbeTimeout)
	defer probeCancel()

	meta, err := probeVideo(probeCtx, limits.FFprobePath, videoPath, limits)
	result.DurationMillis.Probe = time.Since(probeStart).Milliseconds()
	if meta != nil {
		result.Metadata = *meta
	}
	if err != nil {
		return result, err
	}

	if !export {
		// The decode and probe halves are done; the caller decides the frame
		// budget and runs the export through exportKept. The workspace is
		// retained on purpose, so the auto-cleanup must not run.
		failedStage = false
		return result, nil
	}

	maxFrames := input.MaxFramesForThisVideo
	if limits.MaxFramesPerRequest > 0 && (maxFrames <= 0 || maxFrames > limits.MaxFramesPerRequest) {
		maxFrames = limits.MaxFramesPerRequest
	}
	timestamps, err := generateUniformTimestamps(meta.DurationSeconds, maxFrames, limits.MinFramesPerVideo)
	if err != nil {
		return result, err
	}

	if err := exportJobWithTimestamps(ctx, limits, videoPath, timestamps, ws.dir, meta.RotationDegrees, result); err != nil {
		return result, err
	}
	result.DurationMillis.Total = time.Since(start).Milliseconds()
	// Success: the caller owns cleanup from here on.
	failedStage = false
	return result, nil
}

// exportJobWithTimestamps runs the batch FFmpeg export with the downgrade
// ladder and records the frames and their byte sizes onto result.
func exportJobWithTimestamps(ctx context.Context, limits MediaLimits, videoPath string, timestamps []float64, outputDir string, rotationDegrees int, result *ProcessVideoResult) error {
	if err := timeoutOrCancel(ctx); err != nil {
		return err
	}

	// Analyzed candidates already identify actual frames. Nominal FPS rounding
	// is only used by the standalone uniform exporter, which has no analysis.
	normalized := make([]float64, 0, len(timestamps))
	values := make([]FrameCandidate, 0, len(timestamps))
	for i, timestamp := range timestamps {
		if fps := result.Metadata.FPS; len(result.selected) == 0 && isFinitePositive(fps) {
			timestamp = math.Floor((min(timestamp, max(0, result.Metadata.DurationSeconds-1/fps))+1e-9)*fps) / fps
		}
		if len(normalized) > 0 && timestamp <= normalized[len(normalized)-1] {
			continue
		}
		normalized = append(normalized, timestamp)
		if len(result.selected) == len(timestamps) {
			values = append(values, result.selected[i])
		}
	}
	timestamps = normalized

	exportStart := time.Now()
	exportCtx, exportCancel := context.WithTimeout(ctx, limits.ExportTimeout)
	defer exportCancel()

	job := exportJob{
		videoPath:       videoPath,
		timestamps:      timestamps,
		outputDir:       outputDir,
		quality:         limits.JPEGQuality,
		maxLongSide:     min(limits.MaxLongSide, max(result.Metadata.Width, result.Metadata.Height)),
		rotationDegrees: rotationDegrees,
		ffmpegThreads:   limits.FFmpegThreads,
		width:           result.Metadata.Width,
		height:          result.Metadata.Height,
		minimumFrames:   min(len(timestamps), limits.MinFramesPerVideo),
		values:          values,
	}

	frames, err := attemptExportWithDowngrade(exportCtx, limits.FFmpegPath, job, limits)
	if err != nil {
		return err
	}
	if result != nil {
		result.Frames = frames
		result.DurationMillis.Export = time.Since(exportStart).Milliseconds()
	}
	return nil
}

// EncodeFrameToDataURL reads a JPEG frame from disk and returns it as a
// base64-encoded data URL suitable for inclusion in a rewritten request body.
func EncodeFrameToDataURL(framePath string) (string, error) {
	data, err := os.ReadFile(framePath)
	if err != nil {
		return "", wrapError(CodeStorageFailed, "failed to read exported frame", err)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	return "data:image/jpeg;base64," + encoded, nil
}
