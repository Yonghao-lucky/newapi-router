package video_preprocess

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type ExportedFrame struct {
	TimestampSeconds float64
	Path             string
	Bytes            int64
}

type exportJob struct {
	videoPath                                            string
	timestamps                                           []float64
	values                                               []FrameCandidate
	outputDir                                            string
	quality, maxLongSide, rotationDegrees, ffmpegThreads int
	width, height, minimumFrames                         int
}

// exportFrames decodes once in timestamp order. FFmpeg only emits bounded raw
// RGBA frames; Go writes JPEG quality 0–100 directly to private, byte-limited
// files, so neither qscale semantics nor encoder-created file modes can differ
// from the administrator's contract.
func exportFrames(ctx context.Context, ffmpegPath string, job exportJob, limits MediaLimits, frame *image.RGBA) ([]ExportedFrame, error) {
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	if len(job.timestamps) == 0 {
		return nil, newError(CodeImageLimitExceeded, "video has no selected frames")
	}
	width, height := job.width, job.height
	if job.rotationDegrees%180 != 0 {
		width, height = height, width
	}
	if width < 1 || height < 1 {
		return nil, invalidConfig("export requires probed video dimensions")
	}
	scale := min(1.0, float64(job.maxLongSide)/float64(max(width, height)))
	width, height = max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))
	var selection strings.Builder
	for i, ts := range job.timestamps {
		if i > 0 {
			selection.WriteByte('+')
		}
		if len(job.values) == len(job.timestamps) {
			fmt.Fprintf(&selection, "eq(pts\\,%d)", job.values[i].SourcePTS)
		} else {
			fmt.Fprintf(&selection, "eq(selected_n\\,%d)*gte(t\\,%.9f)", i, ts)
		}
	}
	filter := fmt.Sprintf("setpts=PTS-STARTPTS,select=%s,scale=%d:%d,format=rgba", selection.String(), width, height)
	args := []string{"-nostdin", "-hide_banner", "-v", "error"}
	args = append(args, localVideoSafetyArgs(job.videoPath)...)
	args = append(args,
		"-threads", strconv.Itoa(job.ffmpegThreads), "-filter_threads", "1",
		"-max_pixels", strconv.FormatInt(limits.MaxPixels, 10), "-max_alloc", "268435456", "-err_detect", "explode",
		"-i", job.videoPath, "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough", "-frames:v", strconv.Itoa(len(job.timestamps)),
		"-threads", "1", "-f", "rawvideo", "-pix_fmt", "rgba", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, limit: int64(limits.MaxFFmpegStderrBytes)}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, wrapError(CodeExportFailed, "failed to open export stream", err)
	}
	if err = cmd.Start(); err != nil {
		return nil, mediaCommandError(CodeExportFailed, err, "")
	}
	defer reapMediaCommand(cmd)
	if limits.processChanged != nil {
		limits.processChanged(1)
		defer limits.processChanged(-1)
	}
	// Exports and retries run sequentially within one request. Reuse
	// capacity across aspect ratios. ReadFull overwrites every pixel.
	if cap(frame.Pix)/4/width < height {
		*frame = *image.NewRGBA(image.Rect(0, 0, width, height))
	} else {
		frame.Rect = image.Rect(0, 0, width, height)
		frame.Stride = width * 4
		frame.Pix = frame.Pix[:frame.Stride*height]
	}
	frames := make([]ExportedFrame, len(job.timestamps))
	var total int64
	var writer imageBudgetWriter
	buffered := bufio.NewWriterSize(&writer, 32<<10)
	// At the final resolution, an exact PTS identifies the same decoded
	// frame even when other frames are omitted. Only this case permits
	// dropping frames without running the decoder again.
	var remaining []int
	var thumbnail bytes.Buffer
	if job.canDropInPlace() {
		remaining = make([]int, len(frames))
		for i := range remaining {
			remaining[i] = i
		}
	}
	for i, ts := range job.timestamps {
		_, err = io.ReadFull(stdout, frame.Pix)
		if err != nil {
			break
		}
		if remaining != nil {
			if !slices.Contains(remaining, i) {
				continue
			}
			// Only one thumbnail (long side <= 256) is buffered. Free
			// lower-priority files before writing any bytes over budget.
			thumbnail.Reset()
			buffered.Reset(&thumbnail)
			if err = jpeg.Encode(buffered, frame, &jpeg.Options{Quality: job.quality}); err != nil {
				break
			}
			remaining, total, err = job.fitThumbnail(remaining, frames, i, total, limits.MaxTotalImageBytes-int64(thumbnail.Len()))
			if err != nil {
				break
			}
			if !slices.Contains(remaining, i) {
				continue
			}
		}
		path := filepath.Join(job.outputDir, fmt.Sprintf("frame_%04d.jpg", i))
		var file *os.File
		file, err = os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			err = wrapError(CodeStorageFailed, "failed to create exported frame", err)
			break
		}
		writer = imageBudgetWriter{ctx: ctx, writer: file, remaining: limits.MaxTotalImageBytes - total}
		if remaining != nil {
			_, err = writer.Write(thumbnail.Bytes())
		} else {
			buffered.Reset(&writer)
			err = jpeg.Encode(buffered, frame, &jpeg.Options{Quality: job.quality})
		}
		closeErr := file.Close()
		if err != nil {
			if CodeOf(err) == "" {
				err = wrapError(CodeStorageFailed, "failed to write exported frame", err)
			}
			break
		}
		if closeErr != nil {
			err = wrapError(CodeStorageFailed, "failed to close exported frame", closeErr)
			break
		}
		total += writer.written
		frames[i] = ExportedFrame{TimestampSeconds: ts, Path: path, Bytes: writer.written}
	}
	if err != nil {
		_ = cmd.Cancel()
	}
	waitErr := cmd.Wait()
	if ctxErr := timeoutOrCancel(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil && CodeOf(err) != "" {
		return nil, err
	}
	if waitErr != nil {
		return nil, mediaCommandError(CodeExportFailed, waitErr, stderr.String())
	}
	if err != nil {
		return nil, newError(CodeUnsupportedFormat, "video did not contain all selected frames")
	}
	if remaining != nil {
		for dst, src := range remaining {
			frames[dst] = frames[src]
		}
		frames = frames[:len(remaining)]
	}
	return frames, nil
}

func (job exportJob) canDropInPlace() bool {
	return job.quality <= 40 && job.maxLongSide <= minExportLongSide &&
		len(job.values) == len(job.timestamps) && len(job.timestamps) > max(1, job.minimumFrames)
}

// The drop order depends only on importance, never on the size of a JPEG.
// Every overflowing prefix requires the same removals as the complete clip.
// The next frame may itself be discarded, or a future frame may be
// excluded before it reaches the encoder. Never go below minimum coverage.
func (job exportJob) fitThumbnail(remaining []int, frames []ExportedFrame, current int, total, available int64) ([]int, int64, error) {
	for total > available {
		if len(remaining) <= max(1, job.minimumFrames) {
			return nil, total, newError(CodeOutputTooLarge, "exported frames exceed the output byte budget")
		}
		// Preserve the previous downgrade ladder's middle-frame tie break.
		drop := len(remaining) / 2
		for i, index := range remaining {
			if job.values[index].Value < job.values[remaining[drop]].Value {
				drop = i
			}
		}
		index := remaining[drop]
		remaining = slices.Delete(remaining, drop, drop+1)
		if index == current {
			break
		}
		if index < current {
			if err := os.Remove(frames[index].Path); err != nil {
				return nil, total, wrapError(CodeStorageFailed, "failed to remove an exported frame", err)
			}
			total -= frames[index].Bytes
		}
	}
	return remaining, total, nil
}

// imageBudgetWriter refuses before writing beyond the output allowance.
type imageBudgetWriter struct {
	ctx                context.Context
	writer             io.Writer
	remaining, written int64
}

func (w *imageBudgetWriter) Write(data []byte) (int, error) {
	if err := timeoutOrCancel(w.ctx); err != nil {
		return 0, err
	}
	if int64(len(data)) > w.remaining {
		return 0, newError(CodeOutputTooLarge, "exported frames exceed the output byte budget")
	}
	n, err := w.writer.Write(data)
	w.remaining -= int64(n)
	w.written += int64(n)
	return n, err
}

// A later occurrence of the same media can reuse the JPEGs only if this
// export kept the original dimensions, quality and entire selection.
func attemptExportWithDowngrade(ctx context.Context, ffmpegPath string, job exportJob, limits MediaLimits, frame *image.RGBA) ([]ExportedFrame, bool, error) {
	first := true
	for {
		frames, err := exportFrames(ctx, ffmpegPath, job, limits, frame)
		if err == nil {
			return frames, first && len(frames) == len(job.timestamps), nil
		}
		first = false
		// Remove partial output before retrying, so degradation never accumulates
		// abandoned files beyond the request's disk reservation.
		for i := range len(job.timestamps) {
			_ = os.Remove(filepath.Join(job.outputDir, fmt.Sprintf("frame_%04d.jpg", i)))
		}
		if CodeOf(err) != CodeOutputTooLarge || job.canDropInPlace() {
			return nil, false, err
		}
		if job.quality > 40 {
			job.quality = max(40, job.quality-15)
			continue
		}
		if job.maxLongSide > minExportLongSide {
			job.maxLongSide = max(minExportLongSide, job.maxLongSide*3/4)
			continue
		}
		if len(job.timestamps) <= max(1, job.minimumFrames) {
			return nil, false, err
		}
		// Standalone uniform sampling uses selected_n, so removing a
		// timestamp can change which source frame a later timestamp matches.
		drop := len(job.timestamps) / 2
		job.timestamps = append(job.timestamps[:drop:drop], job.timestamps[drop+1:]...)
	}
}
