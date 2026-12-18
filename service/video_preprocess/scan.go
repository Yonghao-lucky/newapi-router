package video_preprocess

import (
	"bytes"

	"github.com/QuantumNous/new-api/relaykit/types"
)

// Chat Completions content part types. The wire strings are repeated here
// rather than imported from the routing detector so that the rewriter stays a
// self-contained JSON transform: the detector's vocabulary is a routing
// concern, this one is the OpenAI request format.
const (
	contentTypeText       = "text"
	contentTypeInputText  = "input_text"
	contentTypeVideoURL   = "video_url"
	contentTypeImageURL   = "image_url"
	contentTypeImage      = "image"
	contentTypeInputImage = "input_image"
)

// VideoPart is a video content part in the original request.
// Its Index is the 1-based video number used in the rewritten marker
// text; MessageIndex and PartIndex state where the part sits in the original
// request so operators can follow a rewrite without seeing any payload.
//
// Positions are only meaningful for the exact body that was scanned.
type VideoPart struct {
	// Index is the 1-based video number within the request.
	Index int
	// MessageIndex is the 0-based index of the owning message or content.
	MessageIndex int
	// PartIndex is the 0-based index within its content or parts array.
	PartIndex int
	// URLBytes bounds the raw payload size for temporary storage reservations.
	URLBytes int64

	// offset and length locate the part value inside the scanned body so the
	// rewrite can splice it in place without re-marshalling the whole request.
	offset int
	length int

	// The opening quote of the media string, or zero for a missing value.
	payloadOffset int
	inlineMIME    string
	dataURL       bool
}

// RequestLayout is the result of locating video content in a request body. It
// holds positions only: no media, no prompt text and no Base64 is retained.
type RequestLayout struct {
	// Videos lists the video parts in request order.
	Videos []VideoPart
	// ExistingImages counts the image parts already present in the request.
	ExistingImages int

	// bodyBytes is the length of the scanned body; Rewrite refuses a body of a
	// different length so stale offsets can never corrupt a request.
	bodyBytes int
	format    types.RelayFormat
}

// ScanChatRequest locates every `video_url` content part and counts the
// existing image parts of a Chat Completions request body.
//
// The body must be valid JSON. A request without a messages array, without
// message content arrays, or without any video reports an empty layout and no
// error, which is how a caller decides to bypass preprocessing.
func ScanChatRequest(body []byte) (*RequestLayout, error) {
	// Chat already passed the router's admission inspection. Use the same
	// byte-range scanner as the other protocols instead of copying messages.
	layout, _, err := scanVideoRequest(nil, bytes.NewReader(body), len(body), types.RelayFormatOpenAI, EngineConfig{})
	if err != nil {
		return nil, wrapError(CodeRewriteFailed, "invalid chat video layout", err)
	}
	return layout, nil
}
