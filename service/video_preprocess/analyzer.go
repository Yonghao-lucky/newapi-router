package video_preprocess

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// AnalysisConfig controls the bounded, sequential low resolution pass. It is
// captured with the rest of a request's settings, never reread mid-job.
type AnalysisConfig struct {
	Width, CandidateLimit                                      int
	ShortFPS, MediumFPS, LongFPS                               float64
	MinGapSeconds                                              float64
	SceneWeight, MotionWeight, SharpnessWeight, TemporalWeight float64
	DuplicateThreshold, BlackThreshold                         float64
}

type FrameCandidate struct {
	Timestamp, Scene, Motion, Sharpness, BlackRatio, Luma float64
	SourcePTS                                             int64
	Hash                                                  uint64
	Value                                                 float64
}

type VideoAnalysis struct {
	Candidates []FrameCandidate
	Complexity float64
}

func (a AnalysisConfig) scanFPS(duration float64) float64 {
	fps := a.ShortFPS
	if duration > 120 {
		fps = a.MediumFPS
	}
	if duration > 600 {
		fps = a.LongFPS
	}
	// Sampling covers the whole duration even when the candidate ceiling binds.
	return min(fps, float64(a.CandidateLimit)/duration)
}

func analyzeVideo(ctx context.Context, kept *ProcessVideoResult, cfg AnalysisConfig) (*VideoAnalysis, error) {
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	if cfg.Width < 1 || cfg.CandidateLimit < 1 {
		return nil, invalidConfig("invalid analysis bounds")
	}
	meta, limits := kept.Metadata, kept.limits
	fps := cfg.scanFPS(meta.DurationSeconds)
	if !isFinitePositive(fps) {
		return nil, invalidConfig("invalid analysis scan rate")
	}
	width, height := meta.Width, meta.Height
	if meta.RotationDegrees%180 != 0 {
		width, height = height, width
	}
	// AnalysisWidth is also a long-side bound for extremely tall input, keeping
	// the two live grayscale buffers below 2 * analysis_width squared bytes.
	scale := min(1.0, float64(cfg.Width)/float64(max(width, height)))
	width, height = max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))
	// Keep the first source frame in each scan interval. The fps filter would
	// synthesize timestamps (and duplicates) that cannot identify VFR frames.
	filter := fmt.Sprintf("setpts=PTS-STARTPTS,select=isnan(prev_selected_t)+gt(floor(t*%.9f)\\,floor(prev_selected_t*%.9f)),trim=end_frame=%d,showinfo@video_analysis=checksum=0,scale=%d:%d,format=gray", fps, fps, cfg.CandidateLimit, width, height)
	args := []string{"-nostdin", "-hide_banner", "-v", "info", "-nostats"}
	args = append(args, localVideoSafetyArgs(kept.workspace.path("video.bin"))...)
	args = append(args,
		"-threads", strconv.Itoa(limits.FFmpegThreads), "-filter_threads", "1",
		"-max_pixels", strconv.FormatInt(limits.MaxPixels, 10), "-max_alloc", "268435456", "-err_detect", "explode",
		"-i", kept.workspace.path("video.bin"), "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough", "-frames:v", strconv.Itoa(cfg.CandidateLimit), "-threads", "1",
		"-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
	cmd := exec.CommandContext(ctx, limits.FFmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	timing := &analysisTimingWriter{diagnostics: &limitedWriter{w: &stderr, limit: int64(limits.MaxFFmpegStderrBytes)}, limit: cfg.CandidateLimit}
	cmd.Stderr = timing
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, wrapError(CodeDecodeFailed, "failed to open video analysis stream", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, mediaCommandError(CodeDecodeFailed, err, "")
	}
	defer reapMediaCommand(cmd)
	if limits.processChanged != nil {
		limits.processChanged(1)
		defer limits.processChanged(-1)
	}
	result := &VideoAnalysis{Complexity: 1}
	current, previous := make([]byte, width*height), make([]byte, width*height)
	var scorer frameScorer
	for range cfg.CandidateLimit {
		_, err = io.ReadFull(stdout, current)
		if err == io.EOF {
			err = nil
			break
		}
		if err != nil {
			break
		}
		candidate := scorer.score(current, previous, width, height)
		result.Candidates = append(result.Candidates, candidate)
		current, previous = previous, current
	}
	if err != nil {
		_ = cmd.Cancel()
	}
	waitErr := cmd.Wait()
	if ctxErr := timeoutOrCancel(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	if waitErr != nil {
		return nil, mediaCommandError(CodeDecodeFailed, waitErr, stderr.String())
	}
	if err != nil || len(result.Candidates) == 0 {
		return nil, newError(CodeUnsupportedFormat, "video analysis produced no complete frames")
	}
	if timing.invalid || len(timing.pts) != len(result.Candidates) {
		return nil, newError(CodeUnsupportedFormat, "video analysis produced invalid source frame timestamps")
	}
	for i := range result.Candidates {
		result.Candidates[i].SourcePTS = timing.pts[i]
		result.Candidates[i].Timestamp = float64(timing.pts[i]) * timing.timeBase
	}
	var changes, sharpness float64
	for _, candidate := range result.Candidates {
		changes += min(1, candidate.Scene*3+candidate.Motion*2)
		sharpness = max(sharpness, candidate.Sharpness)
	}
	result.Complexity += 2 * changes / float64(len(result.Candidates))
	for i := range result.Candidates {
		c := &result.Candidates[i]
		c.Value = cfg.SceneWeight*c.Scene + cfg.MotionWeight*c.Motion
		if sharpness > 0 {
			c.Value += cfg.SharpnessWeight * c.Sharpness / sharpness
		}
	}
	return result, nil
}

// analysisTimingWriter pairs showinfo's exact source PTS with the raw frames.
// Both diagnostics and partial lines are bounded independently of video size.
// exec owns the writer goroutine; results are read only after cmd.Wait.
type analysisTimingWriter struct {
	diagnostics io.Writer
	limit       int
	line        []byte
	discard     bool
	pts         []int64
	timeBase    float64
	invalid     bool
}

func (w *analysisTimingWriter) Write(data []byte) (int, error) {
	written := len(data)
	for len(data) > 0 {
		part, rest, complete := bytes.Cut(data, []byte{'\n'})
		if len(w.line)+len(part) > 4096 {
			w.discard = true
		}
		if !w.discard {
			w.line = append(w.line, part...)
		}
		if complete {
			if !w.discard {
				w.readLine(string(w.line))
			}
			w.line = w.line[:0]
			w.discard = false
		}
		data = rest
	}
	return written, nil
}

func (w *analysisTimingWriter) readLine(line string) {
	if !strings.HasPrefix(line, "[showinfo@video_analysis @ ") {
		_, _ = io.WriteString(w.diagnostics, line+"\n")
		return
	}
	_, detail, ok := strings.Cut(line, "] ")
	if !ok || w.invalid {
		return
	}
	detail = strings.TrimSpace(detail)
	if strings.HasPrefix(detail, "config in time_base:") {
		var numerator, denominator int64
		_, err := fmt.Sscanf(detail, "config in time_base: %d/%d", &numerator, &denominator)
		if err != nil || numerator <= 0 || denominator <= 0 || len(w.pts) > 0 {
			w.invalid = true
			return
		}
		w.timeBase = float64(numerator) / float64(denominator)
		return
	}
	if !strings.HasPrefix(detail, "n:") {
		return
	}
	var index int
	var pts int64
	_, err := fmt.Sscanf(detail, "n:%d pts:%d", &index, &pts)
	if err != nil || index != len(w.pts) || len(w.pts) >= w.limit || w.timeBase <= 0 || pts < 0 || (len(w.pts) > 0 && pts <= w.pts[len(w.pts)-1]) {
		w.invalid = true
		return
	}
	w.pts = append(w.pts, pts)
}

// frameScorer retains only the preceding frame's statistics. Identical
// pixels still yield a candidate with its own source PTS for temporal coverage.
type frameScorer struct {
	histogram [32]int
	last      FrameCandidate
	ready     bool
}

func (s *frameScorer) score(current, previous []byte, width, height int) FrameCandidate {
	if s.ready && bytes.Equal(current, previous) {
		s.last.Scene, s.last.Motion = 0, 0
		return s.last
	}

	var histogram [32]int
	var luma, motion, black int
	var lapSum, lapSquare int64
	for y := range height {
		start := y * width
		row := current[start : start+width]
		old := previous[start : start+width]
		for x, pixel := range row {
			luma += int(pixel)
			delta := int(pixel) - int(old[x])
			motion += max(delta, -delta)
			if pixel < 20 {
				black++
			}
			histogram[pixel/8]++
		}
		if y == 0 || y == height-1 {
			continue
		}
		// Only interior pixels have all four neighbours. The bounded
		// grayscale dimensions keep both integer sums exact.
		above, below := current[start-width:start], current[start+width:start+2*width]
		for x := 1; x < width-1; x++ {
			lap := int64(4*int(row[x]) - int(row[x-1]) - int(row[x+1]) - int(above[x]) - int(below[x]))
			lapSum += lap
			lapSquare += lap * lap
		}
	}

	count := float64(len(current))
	c := FrameCandidate{
		Luma:       float64(luma) / count,
		BlackRatio: float64(black) / count,
		Hash:       perceptualHash(current, width, height),
	}
	if s.ready {
		c.Motion = float64(motion) / (count * 255)
		for i := range histogram {
			c.Scene += math.Abs(float64(histogram[i]-s.histogram[i])) / (2 * count)
		}
	}
	if width > 2 && height > 2 {
		lapCount := float64((width - 2) * (height - 2))
		c.Sharpness = max(0, float64(lapSquare)/lapCount-math.Pow(float64(lapSum)/lapCount, 2))
	}
	s.histogram, s.last, s.ready = histogram, c, true
	return c
}

var hashCosines = func() [8][32]float64 {
	var table [8][32]float64
	for u := range 8 {
		for x := range 32 {
			table[u][x] = math.Cos(float64(2*x+1) * float64(u) * math.Pi / 64)
		}
	}
	return table
}()

func perceptualHash(gray []byte, width, height int) uint64 {
	var rows [32][8]float64
	for y := range 32 {
		sourceY := min(height-1, (2*y+1)*height/64)
		for x := range 32 {
			pixel := float64(gray[sourceY*width+min(width-1, (2*x+1)*width/64)])
			for u := range 8 {
				rows[y][u] += pixel * hashCosines[u][x]
			}
		}
	}
	var coefficients [64]float64
	for v := range 8 {
		for u := range 8 {
			for y := range 32 {
				coefficients[v*8+u] += rows[y][u] * hashCosines[v][y]
			}
		}
	}
	var ordered [63]float64
	copy(ordered[:], coefficients[1:])
	slices.Sort(ordered[:])
	median := ordered[len(ordered)/2]
	var hash uint64
	for i, c := range coefficients[1:] {
		if c > median+1e-6 {
			hash |= uint64(1) << i
		}
	}
	return hash
}

func duplicateCandidate(a, b FrameCandidate, threshold float64) bool {
	// Hashes deliberately ignore DC; brightness guards distinguish otherwise
	// identical blank slides and fades of different luminance.
	return math.Abs(a.Luma-b.Luma) < 12 && float64(bits.OnesCount64(a.Hash^b.Hash))/63 <= threshold
}
