package claude

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
)

// imageSource is where an image block's data is. Claude Code records
// images inline, base64 encoded: pasted into a message, or returned by a
// tool (Read of an image file, screenshots of MCP tools).
type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
}

func (s imageSource) inline() bool { return s.Type == "base64" }

// TranscriptImage returns image n of a transcript line, numbered in the
// order userContent meets them: the message's image blocks, and those of
// its tool results (adapter.TranscriptImager).
func (c *claude) TranscriptImage(line []byte, n int) (string, []byte, bool) {
	return lineImage(line, n)
}

func lineImage(line []byte, n int) (string, []byte, bool) {
	type imageBlock struct {
		Type   string `json:"type"`
		Source struct {
			imageSource
			Data string `json:"data"`
		} `json:"source"`
		Content json.RawMessage `json:"content"`
	}
	var r struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Attachment attachment `json:"attachment"` // sent in mid-turn
	}
	var blocks []imageBlock
	if !decode(line, &r) {
		return "", nil, false
	}
	content := r.Message.Content
	if content == nil {
		content = r.Attachment.Prompt
	}
	if json.Unmarshal(content, &blocks) != nil {
		return "", nil, false
	}
	i := 0
	found := func(b imageBlock) ([]byte, bool) {
		if b.Type != "image" || !b.Source.inline() {
			return nil, false
		}
		if i++; i-1 != n {
			return nil, false
		}
		data, err := base64.StdEncoding.DecodeString(b.Source.Data)
		return data, err == nil
	}
	for _, b := range blocks {
		if data, ok := found(b); ok {
			return b.Source.MediaType, data, true
		}
		if b.Type != "tool_result" {
			continue
		}
		var inner []imageBlock
		if json.Unmarshal(b.Content, &inner) != nil {
			continue
		}
		for _, ib := range inner {
			if data, ok := found(ib); ok {
				return ib.Source.MediaType, data, true
			}
		}
	}
	return "", nil, false
}

// withoutImages returns a transcript line with the data of its inline
// images emptied. A line holds an image of some hundred KB up to three
// times, and decoding JSON reads each of them several times over: without
// them a long transcript parses many times faster.
func withoutImages(line []byte) []byte {
	const (
		key  = `"data":"` // never part of a string: its quotes would be escaped
		near = 64         // how far from the data its "type":"base64" may be
	)
	var out []byte
	done := 0 // line[:done] is in out
	for at := 0; ; {
		i := bytes.Index(line[at:], []byte(key))
		if i < 0 {
			break
		}
		start := at + i + len(key)
		n := bytes.IndexByte(line[start:], '"')
		if n < 0 {
			break
		}
		end := start + n
		at = end
		if n < 1<<10 || line[end-1] == '\\' ||
			!bytes.Contains(line[max(0, start-len(key)-near):start], []byte(`"base64"`)) &&
				!bytes.Contains(line[end:min(len(line), end+near)], []byte(`"base64"`)) {
			continue
		}
		out = append(out, line[done:start]...)
		done = end
	}
	if done == 0 {
		return line
	}
	return append(out, line[done:]...)
}
