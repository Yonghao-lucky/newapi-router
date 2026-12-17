package video_preprocess

import (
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
type nativeScanner struct {
	decoder   *common.JSONTokenDecoder
	layout    *RequestLayout
	maxVideos int
}

func scanNativeRequest(storage common.BodyStorage, format types.RelayFormat, cfg EngineConfig) (*RequestLayout, string, error) {
	var messages, parts string
	switch format {
	case types.RelayFormatOpenAIResponses:
		messages, parts = "input", "content"
	case types.RelayFormatClaude:
		messages, parts = "messages", "content"
	case types.RelayFormatGemini:
		messages, parts = "contents", "parts"
	default:
		return nil, "", errors.New("unknown video request format")
	}

	reader, err := storage.NewReader()
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()
	d := common.NewJSONTokenDecoder(reader)
	s := nativeScanner{
		decoder: d, maxVideos: cfg.MaxVideosPerRequest,
		layout: &RequestLayout{bodyBytes: int(storage.Size()), format: format},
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
		case key == "model" && format != types.RelayFormatGemini:
			token, err := d.Token()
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

func (s *nativeScanner) scanMessages(parts string) error {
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

func (s *nativeScanner) scanParts(messageIndex int) error {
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
		if err := fields.read(d, ""); err != nil {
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
		s.layout.Videos = append(s.layout.Videos, VideoPart{
			Index:        len(s.layout.Videos) + 1,
			MessageIndex: messageIndex,
			PartIndex:    i,
			offset:       start,
			length:       length,
			URLBytes:     int64(length),
			payloadPath:  payload,
			inlineMIME:   mime,
			dataURL:      strings.HasPrefix(fields[payload], "data:"),
		})
	}
	_, err = d.StructuralToken()
	return err
}

// mediaFields holds short discriminators and bounded payload prefixes only
// for the lifetime of a single part. Keys are literal paths into that part.
type mediaFields map[string]string

func (f mediaFields) read(d *common.JSONTokenDecoder, parent string) error {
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
		field := parent + name
		if _, duplicate := f[field]; duplicate {
			return errors.New("ambiguous media field")
		}
		value, err := d.TokenPrefix(512)
		if err != nil {
			return err
		}
		f[field], _ = value.(string)
		if value == json.Delim('{') && parent == "" {
			if err := f.read(d, field+"."); err != nil {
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
	kind := f["type"]
	switch format {
	case types.RelayFormatGemini:
		for _, source := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
			if _, ok := f[source]; !ok {
				continue
			}
			mime := strings.ToLower(strings.TrimSpace(f[source+".mimeType"]))
			if mime == "" {
				mime = strings.ToLower(strings.TrimSpace(f[source+".mime_type"]))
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
			if strings.HasPrefix(mime, "video/") || (mime == "" && videoReferenceMIME(f[uri]) != "") {
				return uri, "", false
			}
		}
		return "", "", false
	case types.RelayFormatClaude:
		mime := strings.ToLower(strings.TrimSpace(f["source.media_type"]))
		videoSource := strings.HasPrefix(mime, "video/")
		if kind == "document" && mime == "" {
			videoSource = videoReferenceMIME(f["source.url"]) != ""
		}
		if kind == "video" || ((kind == "document" || kind == "image") && videoSource) {
			if f["source.type"] == "url" || (f["source.type"] == "" && f["source.url"] != "") {
				return "source.url", "", false
			}
			return "source.data", mime, false
		}
	case types.RelayFormatOpenAIResponses:
		if kind == "input_file" {
			if strings.HasPrefix(strings.ToLower(f["file_data"]), "data:video/") {
				return "file_data", "", false
			}
			url := "file_url"
			if _, ok := f["file_url.url"]; ok {
				url = "file_url.url"
			}
			mime := strings.ToLower(strings.TrimSpace(f["mime_type"]))
			if f[url] != "" && (strings.HasPrefix(mime, "video/") || videoReferenceMIME(f[url]) != "") {
				return url, "", false
			}
			if mime == "" {
				mime = videoReferenceMIME(f["filename"])
			}
			if f["file_data"] != "" && strings.HasPrefix(mime, "video/") {
				return "file_data", mime, false
			}
		}
	}
	switch kind {
	case "input_video", contentTypeVideoURL:
		if _, ok := f["video_url.url"]; ok {
			return "video_url.url", "", false
		}
		if _, ok := f["video_url"]; ok {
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
