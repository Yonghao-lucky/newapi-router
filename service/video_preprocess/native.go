package video_preprocess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// Inspect only message content, never tools, metadata or arbitrary nested JSON.
// Keep byte ranges from the streaming scan so queued requests retain neither
// media nor signed URLs, even when a MIME discriminator follows the payload.
type requestScanner struct {
	decoder   *common.JSONTokenDecoder
	layout    *RequestLayout
	maxVideos int
}

func scanVideoRequest(ctx context.Context, reader io.Reader, size int, format types.RelayFormat, cfg EngineConfig) (*RequestLayout, string, error) {
	var messages, parts string
	switch format {
	case types.RelayFormatOpenAIResponses:
		messages, parts = "input", "content"
	case types.RelayFormatClaude, types.RelayFormatOpenAI:
		messages, parts = "messages", "content"
	case types.RelayFormatGemini:
		messages, parts = "contents", "parts"
	default:
		return nil, "", errors.New("unknown video request format")
	}

	d := common.NewJSONTokenDecoderWithContext(ctx, reader)
	s := requestScanner{
		decoder: d, maxVideos: cfg.MaxVideosPerRequest,
		layout: &RequestLayout{bodyBytes: size, format: format},
	}
	if token, err := d.StructuralToken(); err != nil || token != json.Delim('{') {
		return nil, "", errors.New("expected a request object")
	}
	var model string
	seenMessages := false
	for d.More() {
		key, err := d.TokenPrefix(128)
		if err != nil {
			return nil, "", err
		}
		switch {
		case key == "model" && (format == types.RelayFormatClaude || format == types.RelayFormatOpenAIResponses):
			// Even a fully escaped model fits in six raw bytes per
			// decoded byte. The extra byte rules out prefix matches.
			maxName := 0
			for _, target := range cfg.TargetModels {
				maxName = max(maxName, len(target))
			}
			token, err := d.TokenPrefix(6*maxName + 1)
			name, ok := token.(string)
			if err != nil || !ok || name == "" || model != "" {
				return nil, "", errors.New("expected a single model name")
			}
			model = name
		case key == messages && (model == "" || cfg.IsTargetModel(model)):
			if seenMessages {
				return nil, "", errors.New("duplicate message list")
			}
			seenMessages = true
			if err := s.scanMessages(parts); err != nil {
				return nil, "", err
			}
		default:
			if err := d.Skip(); err != nil {
				return nil, "", err
			}
		}
	}
	if token, err := d.StructuralToken(); err != nil || token != json.Delim('}') {
		return nil, "", errors.New("invalid request object")
	}
	if _, err := d.StructuralToken(); err != io.EOF {
		return nil, "", errors.New("unexpected data after request")
	}
	return s.layout, model, nil
}

func (s *requestScanner) scanMessages(parts string) error {
	d := s.decoder
	token, err := d.StructuralToken()
	if err != nil {
		return err
	}
	if token != json.Delim('[') {
		// Responses also accepts a single plain text input.
		if _, object := token.(json.Delim); object {
			return errors.New("invalid message list")
		}
		return nil
	}
	for i := 0; d.More(); i++ {
		if token, err := d.StructuralToken(); err != nil || token != json.Delim('{') {
			return errors.New("invalid message")
		}
		seen := false
		for d.More() {
			key, err := d.TokenPrefix(128)
			if err != nil {
				return err
			}
			if key != parts {
				if err := d.Skip(); err != nil {
					return err
				}
				continue
			}
			if seen {
				return errors.New("duplicate message content")
			}
			seen = true
			if err := s.scanParts(i); err != nil {
				return err
			}
		}
		if _, err := d.StructuralToken(); err != nil {
			return err
		}
	}
	_, err = d.StructuralToken()
	return err
}

func (s *requestScanner) scanParts(messageIndex int) error {
	d := s.decoder
	token, err := d.StructuralToken()
	if err != nil {
		return err
	}
	if token != json.Delim('[') {
		if _, object := token.(json.Delim); object {
			return errors.New("invalid message content")
		}
		return nil
	}
	for i := 0; d.More(); i++ {
		if token, err := d.StructuralToken(); err != nil || token != json.Delim('{') {
			return errors.New("invalid content part")
		}
		start := int(d.InputOffset()) - 1
		fields := mediaFields{}
		if err := fields.read(d, "", s.layout.format); err != nil {
			return err
		}
		payload, mime, image := fields.media(s.layout.format)
		if image {
			s.layout.ExistingImages++
		}
		if payload == "" {
			continue
		}
		if payload == "source.data" && mime == "" {
			// A Claude Base64 field without a media type must never enter
			// the remote URL download path.
			return errors.New("missing Claude video media type")
		}
		// Retain at most one over-limit entry to trigger the ordinary 413
		// before queueing, even on a request with many tiny video parts.
		if s.maxVideos > 0 && len(s.layout.Videos) > s.maxVideos {
			continue
		}
		length := int(d.InputOffset()) - start
		field := fields[payload]
		s.layout.Videos = append(s.layout.Videos, VideoPart{
			Index:         len(s.layout.Videos) + 1,
			MessageIndex:  messageIndex,
			PartIndex:     i,
			offset:        start,
			length:        length,
			URLBytes:      field.size,
			payloadOffset: field.offset,
			inlineMIME:    mime,
			dataURL:       strings.HasPrefix(field.prefix, "data:"),
		})
	}
	_, err = d.StructuralToken()
	return err
}

// A mediaField holds a bounded prefix and the location of the full string
// for the lifetime of a single part.
type mediaField struct {
	prefix string
	offset int
	size   int64
}

type mediaFields map[string]mediaField

func (f mediaFields) read(d *common.JSONTokenDecoder, parent string, format types.RelayFormat) error {
	var sourceSeen, mimeSeen, uriSeen bool
	for d.More() {
		key, err := d.TokenPrefix(128)
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok {
			return errors.New("invalid media field name")
		}
		field := parent + name
		if format == types.RelayFormatOpenAI && field != "type" && field != "video_url" && field != "video_url.url" {
			if err := d.Skip(); err != nil {
				return err
			}
			continue
		}
		switch name {
		case "inlineData", "inline_data", "fileData", "file_data":
			if sourceSeen {
				return errors.New("multiple media sources")
			}
			sourceSeen = true
		case "mimeType", "mime_type":
			if mimeSeen {
				return errors.New("multiple MIME types")
			}
			mimeSeen = true
		case "fileUri", "file_uri":
			if uriSeen {
				return errors.New("multiple file URIs")
			}
			uriSeen = true
		case "source", "video_url", "file_url", "type", "url", "data", "media_type", "filename":
		default:
			if err := d.Skip(); err != nil {
				return err
			}
			continue
		}
		if _, duplicate := f[field]; duplicate {
			return errors.New("ambiguous media field")
		}
		value, err := d.TokenPrefix(512)
		if err != nil {
			return err
		}
		var entry mediaField
		if prefix, ok := value.(string); ok {
			entry.prefix = prefix
			entry.offset = int(d.StringOffset())
			entry.size = d.InputOffset() - d.StringOffset() - 2
		}
		f[field] = entry
		if value == json.Delim('{') && parent == "" {
			if err := f.read(d, field+".", format); err != nil {
				return err
			}
		} else if _, nested := value.(json.Delim); nested {
			return errors.New("invalid media field")
		}
	}
	_, err := d.StructuralToken()
	return err
}

// media returns the field to replace, the MIME for raw Base64 (empty for
// URLs), and whether the part is an existing image.
func (f mediaFields) media(format types.RelayFormat) (string, string, bool) {
	kind := f["type"].prefix
	switch format {
	case types.RelayFormatGemini:
		for _, source := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
			if _, ok := f[source]; !ok {
				continue
			}
			mime := strings.ToLower(strings.TrimSpace(f[source+".mimeType"].prefix))
			if mime == "" {
				mime = strings.ToLower(strings.TrimSpace(f[source+".mime_type"].prefix))
			}
			if strings.HasPrefix(mime, "image/") {
				return "", "", true
			}
			if source == "inlineData" || source == "inline_data" {
				if strings.HasPrefix(mime, "video/") {
					return source + ".data", mime, false
				}
				continue
			}
			uri := source + ".fileUri"
			if _, ok := f[uri]; !ok {
				uri = source + ".file_uri"
			}
			if strings.HasPrefix(mime, "video/") || (mime == "" && videoReferenceMIME(f[uri].prefix) != "") {
				return uri, "", false
			}
		}
		return "", "", false
	case types.RelayFormatClaude:
		mime := strings.ToLower(strings.TrimSpace(f["source.media_type"].prefix))
		videoSource := strings.HasPrefix(mime, "video/")
		if kind == "document" && mime == "" {
			videoSource = videoReferenceMIME(f["source.url"].prefix) != ""
		}
		if kind == "video" || ((kind == "document" || kind == "image") && videoSource) {
			if f["source.type"].prefix == "url" || (f["source.type"].prefix == "" && f["source.url"].prefix != "") {
				return "source.url", "", false
			}
			return "source.data", mime, false
		}
	case types.RelayFormatOpenAIResponses:
		if kind == "input_file" {
			if strings.HasPrefix(strings.ToLower(f["file_data"].prefix), "data:video/") {
				return "file_data", "", false
			}
			url := "file_url"
			if _, ok := f["file_url.url"]; ok {
				url = "file_url.url"
			}
			mime := strings.ToLower(strings.TrimSpace(f["mime_type"].prefix))
			if f[url].prefix != "" && (strings.HasPrefix(mime, "video/") || videoReferenceMIME(f[url].prefix) != "") {
				return url, "", false
			}
			if mime == "" {
				mime = videoReferenceMIME(f["filename"].prefix)
			}
			if f["file_data"].prefix != "" && strings.HasPrefix(mime, "video/") {
				return "file_data", mime, false
			}
		}
	}
	switch kind {
	case "input_video", contentTypeVideoURL:
		if format == types.RelayFormatOpenAI && kind != contentTypeVideoURL {
			return "", "", false
		}
		if _, ok := f["video_url.url"]; ok {
			return "video_url.url", "", false
		}
		if _, ok := f["video_url"]; ok || format == types.RelayFormatOpenAI {
			return "video_url", "", false
		}
		return "url", "", false
	case contentTypeImage, contentTypeImageURL, contentTypeInputImage:
		return "", "", true
	}
	return "", "", false
}

// A file extension can identify an untyped video input. The media engine
// independently checks the actual container and the configured allowlists.
func videoReferenceMIME(value string) string {
	if data, ok := strings.CutPrefix(value, "data:video/"); ok {
		subtype, _, _ := strings.Cut(data, ";")
		return "video/" + subtype
	}
	name, _, _ := strings.Cut(value, "?")
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".flv":
		return "video/x-flv"
	}
	return ""
}
