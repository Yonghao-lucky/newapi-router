package common

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
)

// JSONTokenDecoder walks JSON structure with a bounded buffer. Skip validates
// strings and nested values without materializing them, so Base64 payloads can
// be inspected for routing without allocating a second request-sized string.
// Scalar decoding remains in the host codec; errors never include payload data.
type JSONTokenDecoder struct {
	reader      *bufio.Reader
	input       jsonStreamInput
	stringStart int64
	stack       []jsonStreamState
	rootRead    bool
	err         error
}

type jsonStreamInput struct {
	io.Reader
	ctx  context.Context
	read int64
}

func (in *jsonStreamInput) Read(p []byte) (int, error) {
	// The first buffer lets the inspector identify a video for completion
	// reporting. Stop before fetching another block of a canceled payload.
	if in.read > 0 && in.ctx != nil {
		if err := in.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := in.Reader.Read(p)
	in.read += int64(n)
	return n, err
}

// InputOffset is the byte position immediately following the last consumed
// token, excluding read-ahead. Call it before More consumes whitespace.
func (d *JSONTokenDecoder) InputOffset() int64 {
	return d.input.read - int64(d.reader.Buffered())
}

// StringOffset returns the opening quote's byte offset for the most recently
// read string token. Together with InputOffset this identifies its raw bytes.
func (d *JSONTokenDecoder) StringOffset() int64 { return d.stringStart }

type jsonStreamState uint8

const (
	jsonObjectFirst jsonStreamState = iota
	jsonObjectKey
	jsonObjectValue
	jsonObjectAfter
	jsonArrayFirst
	jsonArrayValue
	jsonArrayAfter
)

func NewJSONTokenDecoder(reader io.Reader) *JSONTokenDecoder {
	return NewJSONTokenDecoderWithContext(nil, reader)
}

// NewJSONTokenDecoderWithContext checks cancellation between buffered reads,
// including while skipping a single large string.
func NewJSONTokenDecoderWithContext(ctx context.Context, reader io.Reader) *JSONTokenDecoder {
	d := &JSONTokenDecoder{input: jsonStreamInput{Reader: reader, ctx: ctx}}
	d.reader = bufio.NewReaderSize(&d.input, 4096)
	return d
}
func (d *JSONTokenDecoder) peek() (byte, error) {
	for {
		b, err := d.reader.Peek(1)
		if err != nil {
			return 0, err
		}
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = d.reader.ReadByte()
		default:
			return b[0], nil
		}
	}
}
func (d *JSONTokenDecoder) More() bool {
	b, err := d.peek()
	if err != nil {
		d.err = err
		return false
	}
	return b != '}' && b != ']'
}
func (d *JSONTokenDecoder) Token() (json.Token, error) { return d.token(-1) }

// TokenPrefix validates a complete token but captures only the start of a
// string (up to n raw bytes, finishing any escape). Like StructuralToken,
// it omits number payloads. Useful for identifying Data URLs before admission.
func (d *JSONTokenDecoder) TokenPrefix(n int) (json.Token, error) { return d.token(max(0, n)) }

// StructuralToken consumes one token without retaining string/number payloads.
// Delimiters, booleans and null are preserved for structural inspection.
func (d *JSONTokenDecoder) StructuralToken() (json.Token, error) { return d.token(0) }
func (d *JSONTokenDecoder) invalid() (json.Token, error) {
	d.err = errors.New("invalid JSON structure")
	return nil, d.err
}
func (d *JSONTokenDecoder) token(stringLimit int) (json.Token, error) {
	if d.err != nil {
		return nil, d.err
	}
	b, err := d.peek()
	if err != nil {
		return nil, err
	}
	if len(d.stack) == 0 {
		if d.rootRead {
			return d.invalid()
		}
		d.rootRead = true
	} else {
		index := len(d.stack) - 1
		state := d.stack[index]
		switch state {
		case jsonObjectAfter, jsonArrayAfter:
			end := byte('}')
			if state == jsonArrayAfter {
				end = ']'
			}
			if b == end {
				_, _ = d.reader.ReadByte()
				d.stack = d.stack[:index]
				return json.Delim(end), nil
			}
			if b != ',' {
				return d.invalid()
			}
			_, _ = d.reader.ReadByte()
			b, err = d.peek()
			if err != nil {
				return nil, err
			}
			if state == jsonObjectAfter {
				state = jsonObjectKey
			} else {
				state = jsonArrayValue
			}
		case jsonObjectValue:
			if b != ':' {
				return d.invalid()
			}
			_, _ = d.reader.ReadByte()
			b, err = d.peek()
			if err != nil {
				return nil, err
			}
		}
		switch state {
		case jsonObjectFirst:
			if b == '}' {
				_, _ = d.reader.ReadByte()
				d.stack = d.stack[:index]
				return json.Delim('}'), nil
			}
			fallthrough
		case jsonObjectKey:
			if b != '"' {
				return d.invalid()
			}
			value, err := d.stringToken(stringLimit)
			d.stack[index] = jsonObjectValue
			return value, err
		case jsonArrayFirst:
			if b == ']' {
				_, _ = d.reader.ReadByte()
				d.stack = d.stack[:index]
				return json.Delim(']'), nil
			}
			fallthrough
		case jsonArrayValue:
			d.stack[index] = jsonArrayAfter
		case jsonObjectValue:
			d.stack[index] = jsonObjectAfter
		}
	}
	switch b {
	case '{', '[':
		_, _ = d.reader.ReadByte()
		if len(d.stack) >= 10000 {
			return d.invalid()
		}
		state := jsonObjectFirst
		if b == '[' {
			state = jsonArrayFirst
		}
		d.stack = append(d.stack, state)
		return json.Delim(b), nil
	case '"':
		return d.stringToken(stringLimit)
	case 't', 'f', 'n':
		literal := "true"
		var value any = true
		if b == 'f' {
			literal = "false"
			value = false
		}
		if b == 'n' {
			literal = "null"
			value = nil
		}
		for i := range len(literal) {
			actual, err := d.reader.ReadByte()
			if err != nil {
				return nil, err
			}
			if actual != literal[i] {
				return d.invalid()
			}
		}
		return value, nil
	default:
		return d.numberToken(stringLimit < 0)
	}
}
func (d *JSONTokenDecoder) stringToken(limit int) (string, error) {
	d.stringStart = d.InputOffset()
	_, _ = d.reader.ReadByte()
	var raw []byte
	if limit != 0 {
		raw = append(raw, '"')
	}
	for {
		capture := limit < 0 || (limit > 0 && len(raw) <= limit)
		if !capture && d.reader.Buffered() > 0 {
			// Skip ordinary string bytes in place. The slow path still
			// validates escapes, controls and the closing quote, including
			// escapes split across two buffers.
			chunk, _ := d.reader.Peek(d.reader.Buffered())
			n := 0
			for n < len(chunk) && chunk[n] >= 0x20 && chunk[n] != '"' && chunk[n] != '\\' {
				n++
			}
			_, _ = d.reader.Discard(n)
		}
		b, err := d.reader.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '"' {
			break
		}
		if capture {
			raw = append(raw, b)
		}
		if b < 0x20 {
			_, err := d.invalid()
			return "", err
		}
		if b != '\\' {
			continue
		}
		escaped, err := d.reader.ReadByte()
		if err != nil {
			return "", err
		}
		if capture {
			raw = append(raw, escaped)
		}
		switch escaped {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			for range 4 {
				digit, err := d.reader.ReadByte()
				if err != nil {
					return "", err
				}
				if !(digit >= '0' && digit <= '9' || digit >= 'a' && digit <= 'f' || digit >= 'A' && digit <= 'F') {
					_, err := d.invalid()
					return "", err
				}
				if capture {
					raw = append(raw, digit)
				}
			}
		default:
			_, err := d.invalid()
			return "", err
		}
	}
	if limit == 0 {
		return "", nil
	}
	raw = append(raw, '"')
	var value string
	if err := Unmarshal(raw, &value); err != nil {
		return "", errors.New("invalid JSON string")
	}
	return value, nil
}
func (d *JSONTokenDecoder) numberToken(capture bool) (json.Token, error) {
	// Grammar states: sign, integer zero/digits, dot/fraction, exponent/sign/digits.
	state := 0
	var raw []byte
	for {
		next, err := d.reader.Peek(1)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if err == io.EOF {
			break
		}
		b := next[0]
		if b == ',' || b == ']' || b == '}' || b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			break
		}
		digit := b >= '0' && b <= '9'
		switch state {
		case 0:
			if b == '-' {
				state = 1
			} else if b == '0' {
				state = 2
			} else if digit {
				state = 3
			} else {
				return d.invalid()
			}
		case 1:
			if b == '0' {
				state = 2
			} else if digit {
				state = 3
			} else {
				return d.invalid()
			}
		case 2, 3:
			if b == '.' {
				state = 4
			} else if b == 'e' || b == 'E' {
				state = 6
			} else if state == 3 && digit {
			} else {
				return d.invalid()
			}
		case 4:
			if digit {
				state = 5
			} else {
				return d.invalid()
			}
		case 5:
			if b == 'e' || b == 'E' {
				state = 6
			} else if !digit {
				return d.invalid()
			}
		case 6:
			if b == '+' || b == '-' {
				state = 7
			} else if digit {
				state = 8
			} else {
				return d.invalid()
			}
		case 7:
			if digit {
				state = 8
			} else {
				return d.invalid()
			}
		case 8:
			if !digit {
				return d.invalid()
			}
		}
		_, _ = d.reader.ReadByte()
		if capture {
			raw = append(raw, b)
		}
	}
	if state != 2 && state != 3 && state != 5 && state != 8 {
		return d.invalid()
	}
	return json.Number(raw), nil
}
func (d *JSONTokenDecoder) Skip() error {
	token, err := d.StructuralToken()
	if err != nil {
		return err
	}
	opening, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if opening != '{' && opening != '[' {
		_, err := d.invalid()
		return err
	}
	depth := 1
	for depth > 0 {
		token, err = d.StructuralToken()
		if err != nil {
			return err
		}
		if delimiter, ok := token.(json.Delim); ok {
			if delimiter == '{' || delimiter == '[' {
				depth++
			} else {
				depth--
			}
		}
	}
	return nil
}
