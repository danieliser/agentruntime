package mediaredact

import (
	"regexp"
	"strconv"
	"strings"
)

type redactor struct {
	mode  Mode
	count int
	store func(payload, []byte) error
	err   error
	// discard writes discarded markers where store would write references.
	discard bool
}

func (r *redactor) marker(body []byte, mediaType string) string {
	found := describe(body, mediaType)
	if r.store == nil {
		return found.marker()
	}
	if r.err == nil {
		r.err = r.store(found, body)
	}
	if r.discard {
		return found.discarded()
	}
	return found.reference()
}

func (r *redactor) value(value *node, key string, parent *node) *node {
	switch value.kind {
	case kindObject:
		return r.object(value)
	case kindArray:
		for index, item := range value.items {
			value.items[index] = r.value(item, "", value)
		}
		return value
	case kindString:
		if replaced, ok := r.str(value.str, key, parent); ok {
			return stringNode(replaced)
		}
		return value
	default:
		return value
	}
}

func (r *redactor) object(object *node) *node {
	if replacement := r.mediaBlock(object); replacement != nil {
		return replacement
	}
	for index := range object.members {
		object.members[index].value = r.value(object.members[index].value, object.members[index].key, object)
	}
	return object
}

// mediaBlock handles provider content blocks whose shape names the media:
// Claude {"type":"image|document|...","source":{"type":"base64","data":...}},
// OpenAI/Codex {"type":"input_image","image_url":"data:..."} and Codex
// app-server {"type":"image","url":"data:..."}. It returns the replacement
// block, or nil when object is not one (or was redacted in place).
func (r *redactor) mediaBlock(object *node) *node {
	blockType, _ := object.getString("type")
	if source := object.get("source"); source != nil && source.kind == kindObject {
		data, hasData := source.getString("data")
		sourceType, _ := source.getString("type")
		if hasData && data != "" && sourceType != MarkerSourceType && sourceType != ReferenceSourceType && sourceType != DiscardedSourceType {
			mediaType, _ := source.getString("media_type")
			body := payloadBytes(data, sourceType == "base64" || sourceType == "")
			found := describe(body, mediaType)
			r.count++
			if r.mode == ModeTranscript {
				return textBlock("text", found.placeholder(blockType))
			}
			kind := MarkerSourceType
			if r.store != nil {
				kind = ReferenceSourceType
				if r.discard {
					kind = DiscardedSourceType
				}
				if r.err == nil {
					r.err = r.store(found, body)
				}
			}
			members := []member{{key: "type", value: stringNode(kind)}}
			if sourceType != "" {
				members = append(members, member{key: "encoding", value: stringNode(sourceType)})
			}
			members = append(members,
				member{key: "media_type", value: stringNode(found.mediaType)},
				member{key: "byte_length", value: literalNode(strconv.Itoa(found.length))},
				member{key: "sha256", value: stringNode("sha256:" + found.sha256)},
			)
			if r.store != nil && !r.discard {
				members = append(members, member{key: "path", value: stringNode("media/" + found.sha256)})
			}
			for index := range object.members {
				if object.members[index].key == "source" {
					object.members[index].value = objectNode(members...)
				}
			}
			for index := range object.members {
				if object.members[index].key != "source" {
					object.members[index].value = r.value(object.members[index].value, object.members[index].key, object)
				}
			}
			return object
		}
	}
	if r.mode != ModeTranscript {
		return nil
	}
	for _, candidate := range []struct{ blockType, urlKey, textType string }{
		{"input_image", "image_url", "input_text"},
		{"image", "url", "text"},
		{"image", "image_url", "text"},
	} {
		if blockType != candidate.blockType {
			continue
		}
		url, ok := object.getString(candidate.urlKey)
		if !ok {
			continue
		}
		match := dataURLPattern.FindStringSubmatch(url)
		if match == nil || match[0] != url {
			continue
		}
		found := describe(payloadBytes(match[2], true), match[1])
		r.count++
		return textBlock(candidate.textType, found.placeholder("image"))
	}
	return nil
}

func textBlock(blockType, text string) *node {
	return objectNode(member{key: "type", value: stringNode(blockType)}, member{key: "text", value: stringNode(text)})
}

// str redacts one string value. ok is false when it is unchanged.
func (r *redactor) str(value, key string, parent *node) (string, bool) {
	if value == "" || strings.HasPrefix(value, MarkerPrefix) || strings.HasPrefix(value, DiscardedPrefix) || (r.store != nil && strings.HasPrefix(value, "agentd-media:")) {
		return value, false
	}
	if key == "base64" {
		r.count++
		return r.marker(payloadBytes(value, true), siblingMediaType(parent)), true
	}
	if r.store != nil {
		mediaType := ""
		if key == "data" && parent != nil {
			if format, ok := parent.getString("format"); ok && (format == "wav" || format == "mp3") {
				mediaType = "audio/" + format
			} else {
				mediaType = siblingMediaType(parent)
			}
		}
		if key == "file_data" || isMediaType(mediaType) {
			if decoded, ok := decodeBase64(value); ok {
				r.count++
				return r.marker(decoded, mediaType), true
			}
		}
	}
	if len(value) >= minSniffChars && isBase64Text(value) {
		if decoded, ok := decodeBase64(value); ok {
			if mediaType := sniff(decoded); isMediaType(mediaType) {
				r.count++
				return r.marker(decoded, mediaType), true
			}
		}
	}
	text, count := r.redactText(value)
	if count == 0 {
		return value, false
	}
	r.count += count
	return text, true
}

func siblingMediaType(parent *node) string {
	for _, key := range []string{"media_type", "mime_type", "mimeType", "type"} {
		if value, ok := parent.getString(key); ok && strings.Count(value, "/") == 1 && !strings.ContainsAny(value, " ;") {
			return value
		}
	}
	return ""
}

func isBase64Text(value string) bool {
	for index := 0; index < len(value); index++ {
		b := value[index]
		if !isBase64Byte(b) && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

var (
	dataURLPattern = regexp.MustCompile(`data:([A-Za-z0-9.+-]+/[A-Za-z0-9.+-]+)(?:;[A-Za-z0-9.+=-]+)*;base64,([A-Za-z0-9+/=_-]+(?:\r?\n[A-Za-z0-9+/=_-]+)*)`)
	// base64RunPattern finds base64 blocks, including line-wrapped output
	// such as `base64 frame.jpg`. Only runs that decode to media are replaced.
	base64RunPattern = regexp.MustCompile(`[A-Za-z0-9+/]{64,}={0,2}(?:\r?\n[A-Za-z0-9+/]{4,}={0,2})*`)
)

// redactText replaces data URLs and bare base64 media runs inside text.
func (r *redactor) redactText(text string) (string, int) {
	count := 0
	if strings.Contains(text, ";base64,") {
		text = dataURLPattern.ReplaceAllStringFunc(text, func(match string) string {
			parts := dataURLPattern.FindStringSubmatch(match)
			count++
			return r.marker(payloadBytes(parts[2], true), parts[1])
		})
	}
	if !hasLongBase64Run(text) {
		return text, count
	}
	text = base64RunPattern.ReplaceAllStringFunc(text, func(match string) string {
		replaced, ok := r.redactRun(match)
		if ok {
			count++
		}
		return replaced
	})
	return text, count
}

// redactRun replaces a base64 run that decodes to media. A wrapped run may
// have caught a short word on its first or last line, so those are retried
// without that line and kept as text.
func (r *redactor) redactRun(match string) (string, bool) {
	lines := strings.Split(match, "\n")
	for _, bounds := range [][2]int{{0, len(lines)}, {0, len(lines) - 1}, {1, len(lines)}, {1, len(lines) - 1}} {
		start, end := bounds[0], bounds[1]
		if start >= end || (start > 0 || end < len(lines)) && len(lines) < 2 {
			continue
		}
		candidate := strings.Join(lines[start:end], "\n")
		if alphabetChars(candidate) < minSniffChars {
			continue
		}
		decoded, ok := decodeBase64(candidate)
		if !ok {
			continue
		}
		mediaType := sniff(decoded)
		if !isMediaType(mediaType) {
			continue
		}
		parts := append([]string(nil), lines[:start]...)
		parts = append(parts, r.marker(decoded, mediaType))
		parts = append(parts, lines[end:]...)
		return strings.Join(parts, "\n"), true
	}
	return match, false
}

func hasLongBase64Run(text string) bool {
	run := 0
	for index := 0; index < len(text); index++ {
		b := text[index]
		switch {
		case isBase64Byte(b):
			run++
			if run >= minSniffChars {
				return true
			}
		case b == '\n' || b == '\r':
		default:
			run = 0
		}
	}
	return false
}

func alphabetChars(value string) int {
	count := 0
	for index := 0; index < len(value); index++ {
		if value[index] != '\n' && value[index] != '\r' {
			count++
		}
	}
	return count
}
