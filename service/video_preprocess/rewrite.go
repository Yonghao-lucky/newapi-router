package video_preprocess

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// jpegDataURLPrefix is the Data URL prefix every exported frame is written
// with. Frames arrive JPEG-encoded from the media engine, so the rewriter only
// base64-encodes them; it never re-encodes the image itself.
const jpegDataURLPrefix = "data:image/jpeg;base64,"

// Frame is one exported JPEG frame of a video, in video-timeline order at the
// position the sampler chose. The rewriter treats JPEG as an opaque byte string
// and only measures it.
type Frame struct {
	// Timestamp is the frame position in the source video timeline.
	Timestamp time.Duration
	// JPEG is the encoded frame, including its container header.
	JPEG []byte

	// The pipeline can defer reading its private file until encoding, so it
	// only needs one bounded scratch buffer for the whole request.
	exported *ExportedFrame
}

// FrameSet holds the frames extracted from one video of the request, matched to
// VideoPart.Index.
type FrameSet struct {
	// VideoIndex is the 1-based video number in the request layout.
	VideoIndex int
	Frames     []Frame
}

// RewriteLimits are the caller-supplied budgets for one rewrite. The rewriter
// owns no configuration; the caller reads these from its own settings and
// passes the effective values in. A zero budget means "not enforced" and exists
// only for tests and for callers that deliberately run unbounded.
type RewriteLimits struct {
	// MaxImagesPerRequest caps the images the request carries after rewriting,
	// counting the images that were already there.
	MaxImagesPerRequest int
	// MaxOutputImageBytes caps the total encoded size of the frames added by
	// this rewrite.
	MaxOutputImageBytes int64
	// MaxRewrittenBodyBytes caps the size of the rewritten request body.
	MaxRewrittenBodyBytes int64
	// MaxRequestBytes caps the incoming request body. Exceeding it is reported
	// as CodeTooLarge so the middleware can answer 413.
	MaxRequestBytes int64
}

// RewriteInput is the complete input of one rewrite.
type RewriteInput struct {
	// Body is the original request.
	Body []byte
	// Layout is the scan of exactly that body.
	Layout *RequestLayout
	// Frames carries one set per video of the layout.
	Frames []FrameSet
	// IncludeTimestamps controls whether each frame is preceded by its
	// timestamp marker. The per-video header is written either way.
	IncludeTimestamps bool
	Limits            RewriteLimits
}

// RewriteResult describes a successful rewrite.
type RewriteResult struct {
	// Body is the rewritten request, valid JSON of the same content type.
	Body []byte
	// Videos is the number of replaced video parts.
	Videos int
	// ExtractedFrames is the number of frames written into the request.
	ExtractedFrames int
	// ExistingImages is the number of image parts the request already had.
	ExistingImages int
	// TotalImages is ExistingImages plus ExtractedFrames: the image count the
	// AI Router detector will see.
	TotalImages int
	// OutputImageBytes is the total encoded size of the written frames.
	OutputImageBytes int64
	// OriginalBodyBytes and RewrittenBodyBytes describe the size effect of the
	// rewrite, including the removed video Base64.
	OriginalBodyBytes  int64
	RewrittenBodyBytes int64
}

// Rewrite replaces every located video part with its video header and one
// protocol-native timestamped image part per frame, in
// place. Customer text, tools, existing images, unknown extension fields and
// the relative order of all of them are preserved, and the original Base64 is
// removed from the result.
//
// Parts are spliced in scan order, copying the untouched ranges once. The
// input body is never modified.
func Rewrite(ctx context.Context, input RewriteInput) (*RewriteResult, error) {
	body := io.NewSectionReader(bytes.NewReader(input.Body), 0, int64(len(input.Body)))
	return rewriteFromReader(ctx, body, input)
}

func rewriteFromReader(ctx context.Context, source *io.SectionReader, input RewriteInput) (*RewriteResult, error) {
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	layout := input.Layout
	if layout == nil {
		return nil, newError(CodeRewriteFailed, "request video layout is required")
	}
	if len(layout.Videos) == 0 {
		return nil, newError(CodeRewriteFailed, "request contains no video part to rewrite")
	}
	if int(source.Size()) != layout.bodyBytes {
		return nil, newError(CodeRewriteFailed, "request body does not match its video layout")
	}
	if max := input.Limits.MaxRequestBytes; max > 0 && source.Size() > max {
		return nil, newError(CodeTooLarge, "request body exceeds the configured video preprocessing limit")
	}
	if err := validateLimits(input.Limits); err != nil {
		return nil, err
	}

	framesByVideo, err := indexFrames(layout, input.Frames)
	if err != nil {
		return nil, err
	}

	// Budget check first: a request that cannot fit inside the image budget is
	// rejected before a single byte of output is built.
	extracted := 0
	for _, video := range layout.Videos {
		extracted += len(framesByVideo[video.Index])
	}
	result := &RewriteResult{
		Videos:             len(layout.Videos),
		ExtractedFrames:    extracted,
		ExistingImages:     layout.ExistingImages,
		TotalImages:        layout.ExistingImages + extracted,
		OriginalBodyBytes:  source.Size(),
		RewrittenBodyBytes: source.Size(),
	}
	if max := input.Limits.MaxImagesPerRequest; max > 0 && result.TotalImages > max {
		return nil, newError(CodeImageLimitExceeded,
			"request would carry "+strconv.Itoa(result.TotalImages)+" images, above the configured limit of "+strconv.Itoa(max))
	}

	// Only render small JSON fields during the sizing pass. Base64 never
	// needs JSON escaping, so it can go straight into the final buffer.
	prefix, suffix, err := jpegPartTemplate(layout.format)
	if err != nil {
		return nil, err
	}
	headers := make([][]byte, len(layout.Videos))
	var labels [][]byte
	if input.IncludeTimestamps {
		labels = make([][]byte, 0, extracted)
	}
	var maxFileBytes int64
	cursor := 0
	for i, video := range layout.Videos {
		if video.offset < cursor || video.length <= 0 || video.offset > int(source.Size())-video.length {
			return nil, newError(CodeRewriteFailed, "request video position is out of range")
		}
		cursor = video.offset + video.length
		number := strconv.Itoa(video.Index)
		headers[i], err = textPart(layout.format, "以下图片来自视频 "+number+"，按时间顺序动态采样。")
		if err != nil {
			return nil, err
		}
		result.RewrittenBodyBytes += int64(len(headers[i]) - video.length)
		frames := framesByVideo[video.Index]
		total := strconv.Itoa(len(frames))
		for j, frame := range frames {
			size := int64(len(frame.JPEG))
			if frame.exported != nil {
				size = frame.exported.Bytes
				maxFileBytes = max(maxFileBytes, size)
			}
			if size <= 0 {
				return nil, newError(CodeRewriteFailed, "video "+number+" produced an empty frame")
			}
			if input.IncludeTimestamps {
				label, err := textPart(layout.format, "视频 "+number+"，帧 "+strconv.Itoa(j+1)+"/"+total+"，时间戳 "+formatTimestamp(frame.Timestamp))
				if err != nil {
					return nil, err
				}
				labels = append(labels, label)
				result.RewrittenBodyBytes += int64(1 + len(label))
			}
			result.OutputImageBytes += size
			result.RewrittenBodyBytes += int64(1 + len(prefix) + base64.StdEncoding.EncodedLen(int(size)) + len(suffix))
		}
	}
	if max := input.Limits.MaxOutputImageBytes; max > 0 && result.OutputImageBytes > max {
		return nil, newError(CodeOutputTooLarge, "extracted frames exceed the configured output image budget")
	}

	if max := input.Limits.MaxRewrittenBodyBytes; max > 0 && result.RewrittenBodyBytes > max {
		return nil, newError(CodeOutputTooLarge, "rewritten request body exceeds the configured body budget")
	}
	body := make([]byte, 0, result.RewrittenBodyBytes)
	var scratch []byte
	var imageParts map[*ExportedFrame][]byte
	if maxFileBytes > 0 {
		scratch = make([]byte, min(maxFileBytes, jpegChunkBytes)+1)
		// Only identical exports shared by the pipeline can reuse a part.
		// The slices point into this request's output, with no second copy.
		if len(layout.Videos) > 1 {
			imageParts = make(map[*ExportedFrame][]byte)
		}
	}
	cursor = 0
	for i, video := range layout.Videos {
		body, err = appendRequestRange(body, source, cursor, video.offset)
		if err != nil {
			return nil, err
		}
		body = append(body, headers[i]...)
		for _, frame := range framesByVideo[video.Index] {
			if err := timeoutOrCancel(ctx); err != nil {
				return nil, err
			}
			if input.IncludeTimestamps {
				body = append(body, ',')
				body = append(body, labels[0]...)
				labels = labels[1:]
			}
			if part := imageParts[frame.exported]; part != nil {
				body = append(body, part...)
				continue
			}
			start := len(body)
			body = append(body, ',')
			body = append(body, prefix...)
			if frame.exported != nil {
				body, err = appendFrameJPEG(ctx, body, frame.exported, scratch)
				if err != nil {
					return nil, err
				}
			} else {
				body = base64.StdEncoding.AppendEncode(body, frame.JPEG)
			}
			body = append(body, suffix...)
			if frame.exported != nil && imageParts != nil {
				imageParts[frame.exported] = body[start:]
			}
		}
		cursor = video.offset + video.length
	}
	result.Body, err = appendRequestRange(body, source, cursor, int(source.Size()))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Copy just the bytes outside replaced parts into the pre-sized result.
func appendRequestRange(body []byte, source io.ReaderAt, start, end int) ([]byte, error) {
	if start == end {
		return body, nil
	}
	dst := body[len(body) : len(body)+end-start]
	if n, err := source.ReadAt(dst, int64(start)); n != len(dst) || (err != nil && err != io.EOF) {
		return nil, newError(CodeStorageFailed, "failed to read preserved request content")
	}
	return body[:len(body)+len(dst)], nil
}

// indexFrames maps each video number onto its frames, rejecting missing,
// duplicated and unknown frame sets. Every video of the request must produce at
// least one frame; silently dropping a video would change what the model sees.
func indexFrames(layout *RequestLayout, sets []FrameSet) (map[int][]Frame, error) {
	byVideo := make(map[int][]Frame, len(sets))
	for _, set := range sets {
		if _, duplicate := byVideo[set.VideoIndex]; duplicate {
			return nil, newError(CodeRewriteFailed, "duplicate frame set for video "+strconv.Itoa(set.VideoIndex))
		}
		if set.VideoIndex < 1 || set.VideoIndex > len(layout.Videos) {
			return nil, newError(CodeRewriteFailed, "frame set for unknown video "+strconv.Itoa(set.VideoIndex))
		}
		if len(set.Frames) == 0 {
			return nil, newError(CodeRewriteFailed, "video "+strconv.Itoa(set.VideoIndex)+" produced no frames")
		}
		byVideo[set.VideoIndex] = set.Frames
	}
	for _, video := range layout.Videos {
		if _, ok := byVideo[video.Index]; !ok {
			return nil, newError(CodeRewriteFailed, "no frames were extracted for video "+strconv.Itoa(video.Index))
		}
	}
	return byVideo, nil
}

func textPart(format types.RelayFormat, text string) ([]byte, error) {
	part := map[string]any{"text": text}
	switch format {
	case types.RelayFormatOpenAIResponses:
		part["type"] = contentTypeInputText
	case types.RelayFormatGemini:
		// Gemini uses the text field itself as the discriminator.
	default:
		part["type"] = contentTypeText
	}
	rendered, err := common.Marshal(part)
	if err != nil {
		return nil, wrapError(CodeRewriteFailed, "failed to render a text part", err)
	}
	return rendered, nil
}

// jpegPartTemplate marshals the protocol envelope once per request. Only the
// Base64 payload varies between images. No client text enters the template.
func jpegPartTemplate(format types.RelayFormat) (prefix, suffix []byte, err error) {
	const data = "__JPEG_BASE64__"
	var image map[string]any
	switch format {
	case types.RelayFormatOpenAIResponses:
		image = map[string]any{"type": contentTypeInputImage, "image_url": jpegDataURLPrefix + data}
	case types.RelayFormatClaude:
		image = map[string]any{"type": contentTypeImage, "source": map[string]string{
			"type": "base64", "media_type": "image/jpeg", "data": data,
		}}
	case types.RelayFormatGemini:
		image = map[string]any{"inlineData": map[string]string{"mimeType": "image/jpeg", "data": data}}
	default:
		image = map[string]any{"type": contentTypeImageURL, "image_url": map[string]string{"url": jpegDataURLPrefix + data}}
	}
	rendered, err := common.Marshal(image)
	if err != nil {
		return nil, nil, wrapError(CodeRewriteFailed, "failed to render an image part", err)
	}
	prefix, suffix, ok := bytes.Cut(rendered, []byte(data))
	if !ok {
		return nil, nil, newError(CodeRewriteFailed, "missing image payload field")
	}
	return prefix, suffix, nil
}

// formatTimestamp renders a frame position as mm:ss.mmm, growing the minutes
// field without bound for videos longer than an hour.
func formatTimestamp(offset time.Duration) string {
	if offset < 0 {
		offset = 0
	}
	minutes := offset / time.Minute
	seconds := (offset % time.Minute) / time.Second
	millis := (offset % time.Second) / time.Millisecond
	return pad2(int(minutes)) + ":" + pad2(int(seconds)) + "." + pad3(int(millis))
}

func pad2(value int) string {
	if value < 10 {
		return "0" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}

func pad3(value int) string {
	switch {
	case value < 10:
		return "00" + strconv.Itoa(value)
	case value < 100:
		return "0" + strconv.Itoa(value)
	default:
		return strconv.Itoa(value)
	}
}

// validateLimits rejects non-sensical budgets before any work is done.
func validateLimits(limits RewriteLimits) error {
	if limits.MaxImagesPerRequest < 0 {
		return invalidConfig("MaxImagesPerRequest must not be negative")
	}
	if limits.MaxOutputImageBytes < 0 {
		return invalidConfig("MaxOutputImageBytes must not be negative")
	}
	if limits.MaxRewrittenBodyBytes < 0 {
		return invalidConfig("MaxRewrittenBodyBytes must not be negative")
	}
	if limits.MaxRequestBytes < 0 {
		return invalidConfig("MaxRequestBytes must not be negative")
	}
	return nil
}
