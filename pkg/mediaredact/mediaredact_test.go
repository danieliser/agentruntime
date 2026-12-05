package mediaredact

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// syntheticPNG is a tiny but real PNG signature followed by filler, so content
// sniffing recognizes it as image/png. It is synthetic and carries no picture.
func syntheticPNG(size int) []byte {
	data := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for len(data) < size {
		data = append(data, byte(len(data)%251))
	}
	return data
}

func syntheticJPEG(size int) []byte {
	data := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	for len(data) < size {
		data = append(data, byte(len(data)%253))
	}
	return data
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestRecordRedactsClaudeImageBlockInToolResult(t *testing.T) {
	image := syntheticPNG(3000)
	encoded := base64.StdEncoding.EncodeToString(image)
	raw := []byte(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":[{"type":"image","source":{"type":"base64","data":"` + encoded + `","media_type":"image/png"}}]}]},"tool_use_result":{"type":"image","file":{"base64":"` + encoded + `","type":"image/png","originalSize":3000}}}`)

	got, changed := Record(raw)
	if !changed {
		t.Fatal("Record did not report a change")
	}
	if bytes.Contains(got, []byte(encoded)) || bytes.Contains(got, []byte(encoded[:64])) {
		t.Fatalf("redacted record still contains the base64 payload: %s", got)
	}
	if !json.Valid(got) {
		t.Fatalf("redacted record is not valid JSON: %s", got)
	}
	var decoded struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type    string `json:"type"`
				Content []struct {
					Type   string         `json:"type"`
					Source map[string]any `json:"source"`
				} `json:"content"`
			} `json:"content"`
		} `json:"message"`
		ToolUseResult struct {
			File map[string]any `json:"file"`
		} `json:"tool_use_result"`
	}
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatal(err)
	}
	block := decoded.Message.Content[0].Content[0]
	if block.Type != "image" {
		t.Fatalf("block type = %q, want image", block.Type)
	}
	if block.Source["type"] != MarkerSourceType || block.Source["media_type"] != "image/png" ||
		block.Source["byte_length"] != float64(len(image)) || block.Source["sha256"] != digest(image) {
		t.Fatalf("marker = %#v", block.Source)
	}
	if _, ok := block.Source["data"]; ok {
		t.Fatal("marker kept data")
	}
	marker, _ := decoded.ToolUseResult.File["base64"].(string)
	want := MarkerPrefix + "image/png;bytes=3000;sha256=" + strings.TrimPrefix(digest(image), "sha256:")
	if marker != want {
		t.Fatalf("tool_use_result marker = %q, want %q", marker, want)
	}
	// Key order and unrelated fields survive.
	if !bytes.HasPrefix(got, []byte(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_1"`)) {
		t.Fatalf("key order changed: %s", got[:80])
	}
}

func TestRecordIsDeterministicAndIdempotent(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(syntheticJPEG(2000))
	raw := []byte(`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + encoded + `"}}]}}`)
	first, _ := Record(raw)
	second, _ := Record(raw)
	if !bytes.Equal(first, second) {
		t.Fatal("redaction is not deterministic")
	}
	again, changed := Record(first)
	if changed || !bytes.Equal(again, first) {
		t.Fatalf("redacting a marker changed it: %s", again)
	}
}

func TestRecordLeavesOrdinaryRecordsByteExact(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"base64 is an encoding é"}]}}`),
		[]byte(`{"type":"result","subtype":"success","result":"done"}`),
		[]byte(`not json at all`),
		[]byte(`{"type":"user","message":{"content":"` + strings.Repeat("abcdefgh", 200) + `"}}`),
	} {
		got, changed := Record(raw)
		if changed || !bytes.Equal(got, raw) {
			t.Fatalf("ordinary record changed:\n in: %s\nout: %s", raw, got)
		}
	}
}

func TestRecordRedactsDocumentAndAudioSources(t *testing.T) {
	pdf := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("x"), 1000)...)
	encoded := base64.StdEncoding.EncodeToString(pdf)
	raw := []byte(`{"type":"user","message":{"content":[{"type":"document","title":"t","source":{"type":"base64","media_type":"application/pdf","data":"` + encoded + `"}},{"type":"text","text":"read it"}]}}`)
	got, changed := Record(raw)
	if !changed || bytes.Contains(got, []byte(encoded[:40])) {
		t.Fatalf("document not redacted: %s", got)
	}
	if !bytes.Contains(got, []byte(`"type":"document","title":"t","source":{"type":"agentd_redacted","encoding":"base64","media_type":"application/pdf","byte_length":1009`)) {
		t.Fatalf("document marker unexpected: %s", got)
	}
}

func TestRecordRedactsCodexDataURLsAndGeneratedImages(t *testing.T) {
	image := syntheticPNG(1500)
	encoded := base64.StdEncoding.EncodeToString(image)
	raw := []byte(`{"method":"item/completed","params":{"item":{"type":"userMessage","content":[{"type":"image","url":"data:image/png;base64,` + encoded + `"},{"type":"text","text":"what is this"}]}}}`)
	got, changed := Record(raw)
	if !changed || bytes.Contains(got, []byte(encoded[:40])) {
		t.Fatalf("data URL not redacted: %s", got)
	}
	if !bytes.Contains(got, []byte(`"url":"`+MarkerPrefix+`image/png;bytes=1500;sha256=`)) {
		t.Fatalf("data URL marker unexpected: %s", got)
	}
	generated := []byte(`{"method":"item/completed","params":{"item":{"type":"imageGeneration","result":"` + encoded + `"}}}`)
	got, changed = Record(generated)
	if !changed || bytes.Contains(got, []byte(encoded[:40])) {
		t.Fatalf("generated image not redacted: %s", got)
	}
}

func TestRecordRedactsBase64EmbeddedInText(t *testing.T) {
	image := syntheticJPEG(4000)
	wrapped := base64.StdEncoding.EncodeToString(image)
	var lines []string
	for len(wrapped) > 76 {
		lines = append(lines, wrapped[:76])
		wrapped = wrapped[76:]
	}
	lines = append(lines, wrapped)
	text := "Here is the frame\n" + strings.Join(lines, "\n") + "\nend"
	textJSON, _ := json.Marshal(text)
	raw := []byte(`{"type":"user","message":{"content":[{"type":"tool_result","content":` + string(textJSON) + `}]}}`)
	got, changed := Record(raw)
	if !changed || bytes.Contains(got, []byte(lines[3])) {
		t.Fatalf("embedded base64 not redacted: %s", got)
	}
	if !bytes.Contains(got, []byte("Here is the frame")) || !bytes.Contains(got, []byte("end")) {
		t.Fatalf("surrounding text lost: %s", got)
	}
	// Plain stderr text with a data URL.
	line := []byte("warning: data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(image) + " dropped")
	got, changed = Record(line)
	if !changed || !bytes.HasPrefix(got, []byte("warning: "+MarkerPrefix+"image/jpeg;bytes=4000;sha256=")) || !bytes.HasSuffix(got, []byte(" dropped")) {
		t.Fatalf("text data URL not redacted: %s", got)
	}
}

func TestTranscriptKeepsProviderValidBlocks(t *testing.T) {
	image := syntheticPNG(2000)
	encoded := base64.StdEncoding.EncodeToString(image)
	claude := []byte(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}]}}`)
	got, changed := Transcript(claude)
	if !changed || bytes.Contains(got, []byte(encoded[:40])) {
		t.Fatalf("transcript not redacted: %s", got)
	}
	if !bytes.Contains(got, []byte(`"content":[{"type":"text","text":"[image redacted by AgentD: image/png, 2000 bytes, sha256:`)) {
		t.Fatalf("transcript placeholder unexpected: %s", got)
	}
	codex := []byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + encoded + `"}]}}`)
	got, changed = Transcript(codex)
	if !changed || !bytes.Contains(got, []byte(`{"type":"input_text","text":"[image redacted by AgentD: image/png, 2000 bytes`)) {
		t.Fatalf("codex transcript placeholder unexpected: %s", got)
	}
}

func TestLinesRedactsEachRecord(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(syntheticPNG(1000))
	data := []byte("{\"a\":1}\n{\"type\":\"image\",\"source\":{\"type\":\"base64\",\"media_type\":\"image/png\",\"data\":\"" + encoded + "\"}}\nplain\n")
	got, changed := Lines(data, ModeRecord)
	if !changed || bytes.Contains(got, []byte(encoded[:40])) {
		t.Fatalf("lines not redacted: %s", got)
	}
	if !bytes.HasPrefix(got, []byte("{\"a\":1}\n")) || !bytes.HasSuffix(got, []byte("\nplain\n")) {
		t.Fatalf("line framing changed: %q", got)
	}
}
