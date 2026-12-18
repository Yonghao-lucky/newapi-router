package video_preprocess

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"math/bits"
	"os"
	"strconv"
	"strings"
)

// Limit the metadata before the comma independently from the video's byte
// budget, including when a malformed field contains no comma at all.
const maxVideoDataURLHeader = 64 << 10

// VideoInput represents one inline or remote video. The engine never
// keeps a decoded copy of it in memory and never writes it under a name taken
// from the client.
type VideoInput struct {
	// URL is the full data URL, for example:
	//   data:video/mp4;base64,AAAAIGZ0eXBpc29t...
	URL string

	// Index is the caller's own ordinal for this video. It is copied into
	// Result.Videos so a caller can map frames back to the content block it
	// extracted the video from, and is never used to build a path.
	Index int

	// The request processor borrows a Data URL or raw Base64 directly from
	// the request. Only raw Base64 has a separate inline MIME type.
	inline     []byte
	stream     *io.SectionReader
	inlineMIME string
}

// videoDataURL is the parsed shape of a video Data URL.
type videoDataURL struct {
	mime    string
	payload []byte
	stream  *bufio.Reader
	rawSize int64

	// padded reports whether the base64 payload ended in '='. Padded and
	// unpadded payloads are both accepted; see SizeHint.
	padded bool
}

// SizeHint is exact for an in-memory payload. JSON escapes make the
// streamed length unknown, so enforce that limit incrementally.
func (u videoDataURL) SizeHint() int64 {
	if u.padded {
		padding := 1
		if bytes.HasSuffix(u.payload, []byte("==")) {
			padding++
		}
		return int64(base64.StdEncoding.DecodedLen(len(u.payload)) - padding)
	}
	return int64(base64.StdEncoding.WithPadding(base64.NoPadding).DecodedLen(len(u.payload)))
}

// parseVideoDataURL strictly parses a Base64 video Data URL.
//
// Rules:
//   - the scheme must be "data:";
//   - the media type must carry a base64 marker and a video/* MIME type;
//   - the MIME type must be in the caller's allowlist when one is supplied;
//   - remote URLs are handled separately by the restricted downloader;
//   - the payload must be valid, canonical base64.
//
// It returns the decoded payload length estimate, not the payload itself.
func parseVideoDataURL(raw []byte, allowedMIMEs []string) (videoDataURL, int64, error) {
	comma := bytes.IndexByte(raw[:min(len(raw), maxVideoDataURLHeader+1)], ',')
	if comma < 0 {
		return videoDataURL{}, 0, newError(CodeInvalidDataURL, "data URL is missing its payload separator")
	}
	mediaType, err := videoDataURLType(raw[:comma])
	if err != nil {
		return videoDataURL{}, 0, err
	}
	return parseInlineVideo(mediaType, raw[comma+1:], allowedMIMEs)
}

func videoDataURLType(header []byte) (string, error) {
	meta, ok := bytes.CutPrefix(header, []byte("data:"))
	if !ok {
		return "", newError(CodeInvalidDataURL, "video url is not a data URL")
	}
	mediaType, params, _ := bytes.Cut(meta, []byte(";"))
	if len(mediaType) == 0 {
		return "", newError(CodeInvalidDataURL, "data URL is missing a media type")
	}
	var base64Encoded, unsupported bool
	for param := range bytes.SplitSeq(params, []byte(";")) {
		trimmed := bytes.TrimSpace(param)
		if len(trimmed) == 6 && equalFoldASCII(string(trimmed), "base64") {
			base64Encoded = true
		} else if len(trimmed) != 0 {
			unsupported = true
		}
	}
	if !base64Encoded {
		return "", newError(CodeInvalidDataURL, "only base64 data URLs are supported")
	}
	if unsupported {
		return "", newError(CodeInvalidDataURL, "unsupported data URL parameter")
	}
	return string(mediaType), nil
}

func inlineVideoMIME(mediaType string, allowedMIMEs []string) (string, error) {
	mime := strings.ToLower(strings.TrimSpace(mediaType))
	group, _, ok := strings.Cut(mime, "/")
	if !ok {
		return "", newError(CodeInvalidDataURL, "data URL media type is not a MIME type")
	}
	if group != "video" {
		return "", newError(CodeUnsupportedFormat, "data URL media type is not a video type")
	}
	if len(allowedMIMEs) > 0 && !containsFold(allowedMIMEs, mime) {
		return "", newError(CodeUnsupportedFormat, "video MIME type is not enabled")
	}
	return mime, nil
}

func parseInlineVideo(mediaType string, payload []byte, allowedMIMEs []string) (videoDataURL, int64, error) {
	if len(payload) == 0 {
		return videoDataURL{}, 0, newError(CodeInvalidDataURL, "video payload is empty")
	}
	mime, err := inlineVideoMIME(mediaType, allowedMIMEs)
	if err != nil {
		return videoDataURL{}, 0, err
	}
	u := videoDataURL{mime: mime, payload: payload}
	u.padded = payload[len(payload)-1] == '='
	if !u.padded {
		// Accept unpadded payloads too, but require the alphabet to be intact
		// so a stray character is a decode failure and not silently dropped.
		if n := len(payload) % 4; n == 1 {
			return videoDataURL{}, 0, newError(CodeInvalidBase64, "base64 payload length is not valid")
		}
	} else if len(payload)%4 != 0 {
		return videoDataURL{}, 0, newError(CodeInvalidBase64, "padded base64 payload length is not a multiple of four")
	}

	return u, u.SizeHint(), nil
}

// inlineString reads a string already validated by the JSON scanner. Only
// ASCII escapes can contribute to Base64. Compact them in the caller's buffer,
// finishing a split escape directly from the bounded source.
type inlineString struct {
	src  *io.SectionReader
	left int64
	tail [5]byte
}

func (s *inlineString) Read(dst []byte) (int, error) {
	if s.left == 0 {
		return 0, io.EOF
	}
	n, err := io.ReadFull(s.src, dst[:min(int64(len(dst)), s.left)])
	if err != nil {
		return 0, wrapError(CodeStorageFailed, "short read of video payload", err)
	}
	s.left -= int64(n)
	raw := dst[:n]
	written := 0
	for {
		i := bytes.IndexByte(raw, '\\')
		if i < 0 {
			return written + copy(dst[written:], raw), nil
		}
		written += copy(dst[written:], raw[:i])
		raw = raw[i+1:]
		escape := raw
		size := 1
		if len(raw) == 0 || raw[0] == 'u' && len(raw) < 5 {
			// Escapes span at most five more bytes. Stay within the
			// field even if the backing file has been truncated.
			tail := s.tail[:]
			copy(tail, raw)
			if len(raw) == 0 {
				if _, err := io.ReadFull(s.src, tail[:1]); err != nil {
					return 0, newError(CodeStorageFailed, "short read of JSON escape")
				}
				s.left--
			}
			if tail[0] == 'u' {
				missing := tail[max(1, len(raw)):]
				if _, err := io.ReadFull(s.src, missing); err != nil {
					return 0, newError(CodeStorageFailed, "short read of JSON escape")
				}
				s.left -= int64(len(missing))
			}
			escape = tail
		}
		switch escape[0] {
		case '/':
			dst[written] = '/'
		case 'r':
			dst[written] = '\r'
		case 'n':
			dst[written] = '\n'
		case 'f':
			dst[written] = '\f'
		case 't':
			dst[written] = '\t'
		case 'u':
			value, err := strconv.ParseUint(string(escape[1:5]), 16, 7)
			if err != nil {
				return 0, newError(CodeInvalidBase64, "video payload is not canonical base64")
			}
			dst[written] = byte(value)
			size = 5
		default:
			return 0, newError(CodeInvalidBase64, "video payload is not canonical base64")
		}
		written++
		raw = raw[min(len(raw), size):]
	}
}

func parseStreamedVideo(video VideoInput, allowedMIMEs []string) (videoDataURL, error) {
	size := 4096
	if video.inlineMIME == "" {
		size = int(min(video.stream.Size(), int64(maxVideoDataURLHeader+1)))
	}
	reader := bufio.NewReaderSize(&inlineString{src: video.stream, left: video.stream.Size()}, size)
	mediaType := video.inlineMIME
	if mediaType == "" {
		header, err := reader.ReadSlice(',')
		if err != nil {
			if CodeOf(err) != "" {
				return videoDataURL{}, err
			}
			return videoDataURL{}, newError(CodeInvalidDataURL, "invalid video data URL header")
		}
		mediaType, err = videoDataURLType(header[:len(header)-1])
		if err != nil {
			return videoDataURL{}, err
		}
	}
	mime, err := inlineVideoMIME(mediaType, allowedMIMEs)
	if err != nil {
		return videoDataURL{}, err
	}
	return videoDataURL{mime: mime, stream: reader, rawSize: video.stream.Size()}, nil
}

// decodeVideoDataURL decodes the payload of u into dst, refusing to write more
// than maxBytes. The base64 text is decoded in blocks so the caller never
// holds a second full copy of the video in memory and the decoded video never
// lands anywhere except dst.
//
// It returns video_too_large as soon as the bound is crossed, before the
// offending block is written.
func decodeVideoDataURL(ctx context.Context, u videoDataURL, dst io.Writer, maxBytes int64) (int64, error) {
	if hint := u.SizeHint(); hint > maxBytes {
		return 0, newError(CodeTooLarge, "decoded video exceeds the decoded size limit")
	}

	payload := u.payload
	const blockChars = 256 * 1024 // multiple of 4, roughly 192 KiB decoded
	var written int64
	var encoded []byte
	size := min(blockChars, len(payload))
	if u.stream != nil {
		size = int(min(int64(blockChars), max(1, u.rawSize)))
		encoded = make([]byte, size)
	}
	buf := make([]byte, base64.RawStdEncoding.DecodedLen(size))
	for len(payload) > 0 || u.stream != nil {
		if err := timeoutOrCancel(ctx); err != nil {
			return written, err
		}
		var chunk []byte
		if u.stream == nil {
			take := min(blockChars, len(payload))
			chunk, payload = payload[:take], payload[take:]
		} else {
			n, err := io.ReadFull(u.stream, encoded)
			if err == io.EOF {
				break
			}
			if err != nil && err != io.ErrUnexpectedEOF {
				return written, err
			}
			chunk = encoded[:n]
		}
		if bytes.IndexByte(chunk, '\r') >= 0 || bytes.IndexByte(chunk, '\n') >= 0 {
			return written, newError(CodeInvalidBase64, "video payload is not canonical base64")
		}
		decoder := base64.RawStdEncoding.Strict()
		if chunk[len(chunk)-1] == '=' {
			if u.stream != nil {
				if _, err := u.stream.Peek(1); err != io.EOF {
					if err != nil {
						return written, err
					}
					return written, newError(CodeInvalidBase64, "base64 padding appears before the end of the payload")
				}
			} else if len(payload) != 0 {
				return written, newError(CodeInvalidBase64, "base64 padding appears before the end of the payload")
			}
			decoder = base64.StdEncoding.Strict()
		}
		n, err := decoder.Decode(buf, chunk)
		if err != nil {
			return written, wrapError(CodeInvalidBase64, "video payload is not valid base64", err)
		}
		if written+int64(n) > maxBytes {
			return written, newError(CodeTooLarge, "decoded video exceeds the decoded size limit")
		}
		count, err := dst.Write(buf[:n])
		if err == nil && count != n {
			err = io.ErrShortWrite
		}
		if err != nil {
			return written, wrapError(CodeStorageFailed, "failed to write the decoded video", err)
		}
		written += int64(n)
	}
	if written == 0 {
		return 0, newError(CodeInvalidDataURL, "video payload is empty")
	}
	return written, nil
}

// sniffContainer returns a rough container label from the leading magic bytes
// of a decoded video. It is a cheap sanity signal used only to reject media
// whose declared MIME type contradicts its content before ffprobe is spawned.
func sniffContainer(head []byte) string {
	switch {
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		return "mov"
	case len(head) >= 4 && string(head[0:4]) == "\x1a\x45\xdf\xa3":
		_, header, _, ok := readEBMLElement(head)
		if !ok {
			return ""
		}
		var docType string
		for len(header) > 0 {
			id, value, rest, valid := readEBMLElement(header)
			if !valid {
				return ""
			}
			if id == 0x4282 { // EBML DocType, not the shared demuxer name.
				if docType != "" || (string(value) != "webm" && string(value) != "matroska") {
					return ""
				}
				docType = string(value)
			}
			header = rest
		}
		return docType
	case len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "AVI ":
		return "avi"
	case len(head) >= 4 && string(head[0:4]) == "FLV\x01":
		return "flv"
	default:
		return ""
	}
}

// readEBMLElement only accepts fully contained, known-size elements. The caller
// supplies a bounded header, so neither sizes nor allocations trust the file.
func readEBMLElement(data []byte) (uint64, []byte, []byte, bool) {
	if len(data) == 0 || data[0] == 0 {
		return 0, nil, nil, false
	}
	idBytes := 9 - bits.Len8(data[0])
	if idBytes > 4 || len(data) <= idBytes || data[idBytes] == 0 {
		return 0, nil, nil, false
	}
	var id uint64
	for _, b := range data[:idBytes] {
		id = id<<8 | uint64(b)
	}
	sizeBytes := 9 - bits.Len8(data[idBytes])
	if len(data) < idBytes+sizeBytes {
		return 0, nil, nil, false
	}
	size := uint64(data[idBytes] & (0xff >> sizeBytes))
	for _, b := range data[idBytes+1 : idBytes+sizeBytes] {
		size = size<<8 | uint64(b)
	}
	data = data[idBytes+sizeBytes:]
	if size == uint64(1)<<(7*sizeBytes)-1 || size > uint64(len(data)) {
		return 0, nil, nil, false
	}
	return id, data[:size], data[size:], true
}

// MIME/container matching is shared by Data URLs and downloaded files. MP4
// and MOV retain their existing family behavior; MKV is not WebM.
func videoContainerForMIME(mime string) string {
	switch strings.ToLower(mime) {
	case "video/mp4", "video/quicktime":
		return "mov"
	case "video/webm":
		return "webm"
	case "video/x-matroska":
		return "matroska"
	case "video/x-msvideo", "video/avi":
		return "avi"
	case "video/x-flv":
		return "flv"
	default:
		return ""
	}
}

// readHead reads at most n leading bytes from path without consuming or
// retaining the rest of the file.
func readHead(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:read], nil
}
