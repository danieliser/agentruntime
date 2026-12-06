// Package mediaredact replaces image, audio and document payloads in provider
// records with small markers before AgentD stores them.
//
// A marker keeps the payload's media type, decoded byte length and SHA-256,
// so a stored record can still be debugged and correlated without its
// content. Records without media are returned byte-for-byte unchanged.
package mediaredact

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Mode selects the marker shape.
type Mode uint8

const (
	// ModeRecord is for AgentD's own stored records (events, logs). Media
	// blocks keep their type and get a structured marker source.
	ModeRecord Mode = iota
	// ModeTranscript is for provider transcripts that a provider may read back
	// on resume. Media blocks become provider-valid text blocks.
	ModeTranscript
)

const (
	// MarkerSourceType replaces a content block's source type in ModeRecord.
	MarkerSourceType = "agentd_redacted"
	// MarkerPrefix starts every marker that replaces a string value.
	MarkerPrefix = "agentd-redacted:"

	// minSniffChars is the shortest bare base64 run checked for media by
	// content sniffing. Known media structures are redacted at any size.
	minSniffChars = 512
)

// Record redacts one stored record (a JSON line or plain text). It returns raw
// itself and false when nothing was redacted.
func Record(raw []byte) ([]byte, bool) {
	out, count := Redact(raw, ModeRecord)
	return out, count > 0
}

// Transcript redacts one provider transcript line so the provider can still
// resume from it. It returns raw itself and false when nothing was redacted.
func Transcript(raw []byte) ([]byte, bool) {
	out, count := Redact(raw, ModeTranscript)
	return out, count > 0
}

// Redact returns the redacted record and how many payloads were replaced.
// When count is zero, out is raw itself.
func Redact(raw []byte, mode Mode) (out []byte, count int) {
	return transform(raw, &redactor{mode: mode})
}

func transform(raw []byte, r *redactor) ([]byte, int) {
	if !MayContainMedia(raw) && (r.store == nil || !mayContainReferenceMedia(raw)) {
		return raw, 0
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if root, err := parseJSON(trimmed); err == nil {
			root = r.value(root, "", nil)
			if r.count == 0 {
				return raw, 0
			}
			encoded, err := encodeJSON(root)
			if err != nil {
				return raw, 0
			}
			start := bytes.Index(raw, trimmed)
			result := make([]byte, 0, start+len(encoded)+len(raw)-start-len(trimmed))
			result = append(result, raw[:start]...)
			result = append(result, encoded...)
			result = append(result, raw[start+len(trimmed):]...)
			return result, r.count
		}
	}
	text, replaced := r.redactText(string(raw))
	if replaced == 0 {
		return raw, 0
	}
	return []byte(text), replaced
}

// Lines applies Redact to every newline-delimited record in data.
func Lines(data []byte, mode Mode) ([]byte, bool) {
	out, count := LinesCount(data, mode)
	return out, count > 0
}

// LinesCount is Lines plus the number of payloads replaced.
func LinesCount(data []byte, mode Mode) ([]byte, int) {
	if !MayContainMedia(data) {
		return data, 0
	}
	var result bytes.Buffer
	total := 0
	rest := data
	for len(rest) > 0 {
		line := rest
		newline := bytes.IndexByte(rest, '\n')
		if newline >= 0 {
			line = rest[:newline]
			rest = rest[newline+1:]
		} else {
			rest = nil
		}
		redacted, count := Redact(line, mode)
		total += count
		result.Write(redacted)
		if newline >= 0 {
			result.WriteByte('\n')
		}
	}
	if total == 0 {
		return data, 0
	}
	return result.Bytes(), total
}

// MayContainMedia is a cheap prefilter. False means Redact would return the
// input unchanged.
func MayContainMedia(raw []byte) bool {
	if bytes.Contains(raw, []byte("base64")) {
		return true
	}
	run := 0
	for index := 0; index < len(raw); index++ {
		b := raw[index]
		switch {
		case isBase64Byte(b):
			run++
			if run >= minSniffChars {
				return true
			}
		case b == '\n' || b == '\r':
			// Wrapped base64 keeps its run across line breaks.
		case b == '\\' && index+1 < len(raw) && (raw[index+1] == 'n' || raw[index+1] == 'r' || raw[index+1] == '/'):
			index++
			if raw[index] == '/' {
				run++
			}
		default:
			run = 0
		}
	}
	return false
}

func isBase64Byte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '=' || b == '-' || b == '_'
}

// payload describes one removed payload.
type payload struct {
	mediaType string
	length    int
	sha256    string
}

func describe(data []byte, mediaType string) payload {
	sum := sha256.Sum256(data)
	if mediaType == "" {
		mediaType = sniff(data)
	}
	return payload{mediaType: mediaType, length: len(data), sha256: hex.EncodeToString(sum[:])}
}

func (p payload) marker() string {
	return MarkerPrefix + p.mediaType + ";bytes=" + strconv.Itoa(p.length) + ";sha256=" + p.sha256
}

func (p payload) placeholder(kind string) string {
	if kind == "" {
		kind = "media"
	}
	return fmt.Sprintf("[%s redacted by AgentD: %s, %d bytes, sha256:%s]", kind, p.mediaType, p.length, p.sha256)
}

// sniff names the media type of decoded bytes, or octet-stream.
func sniff(data []byte) string {
	detected := http.DetectContentType(data)
	if semicolon := strings.IndexByte(detected, ';'); semicolon >= 0 {
		detected = detected[:semicolon]
	}
	return strings.TrimSpace(detected)
}

// isMediaType reports whether a sniffed type is image, audio, video or PDF.
func isMediaType(mediaType string) bool {
	return strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(mediaType, "audio/") ||
		strings.HasPrefix(mediaType, "video/") || mediaType == "application/pdf"
}

// decodeBase64 decodes standard, unpadded and URL-safe base64, ignoring
// line breaks. ok is false when value is not base64.
func decodeBase64(value string) ([]byte, bool) {
	compact := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, value)
	if compact == "" {
		return nil, false
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		candidate := compact
		if encoding == base64.RawStdEncoding || encoding == base64.RawURLEncoding {
			candidate = strings.TrimRight(compact, "=")
		}
		if decoded, err := encoding.DecodeString(candidate); err == nil {
			return decoded, true
		}
	}
	return nil, false
}

// payloadBytes returns the bytes a string carries: decoded base64 when it
// decodes, otherwise the string itself.
func payloadBytes(value string, base64Encoded bool) []byte {
	if base64Encoded {
		if decoded, ok := decodeBase64(value); ok {
			return decoded
		}
	}
	return []byte(value)
}
