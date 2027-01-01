// Package transcript turns the conversation files agent CLIs write into
// chat entries for the dashboard.
//
// Claude Code and Codex both append one JSON event per line (JSONL) to a
// transcript file while they run. Each adapter that knows its CLI's format
// parses it one line at a time (adapter.Transcripter); this package reads
// the file: forward from an offset for new lines, or backward from an
// offset for older ones. It only ever consumes complete lines, so a line
// the CLI is still writing is picked up by the next read.
package transcript

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"
)

// Entry kinds.
const (
	// User is what the user typed.
	User = "user"
	// Assistant is the agent's reply text.
	Assistant = "assistant"
	// Tool is a tool call: Name, a one-line Text, the full input in Detail,
	// and Output when the format records the result with the call.
	Tool = "tool"
	// Result is the Output of the Tool entry with the same ID, for formats
	// that record it separately.
	Result = "result"
	// Note is anything else worth showing: a slash command, an interrupted
	// turn, a compacted conversation, an API error.
	Note = "note"
	// Task is a background task that ended (a workflow, a background
	// command or agent): Text sums it up, ID is the Tool entry that
	// started it, Name how it ended (completed, failed, killed), Output
	// what it returned, and Error marks one that failed.
	Task = "task"
	// Message is a message from another agent (a teammate, a subagent
	// handing back its report, another session): Name is who sent it, Text
	// its one-line summary if it has one, Output the message, Color the
	// sender's color, and Error marks a teammate that stopped on a failure.
	Message = "message"
	// Title is the title the agent CLI gave the conversation (Text); a
	// later one replaces an earlier. Not a message: chats do not show it.
	Title = "title"
)

// Interrupted is the Text of the Note a turn the user interrupted leaves.
const Interrupted = "interrupted"

// Compacted is the Text of the Note a compacted conversation leaves.
const Compacted = "compacted"

// Entry is one item of a chat.
type Entry struct {
	Kind string `json:"kind"`
	// ID links a Result or a Task to its Tool. It is set only on Tool
	// entries whose output comes later, in a Result: a Tool with an ID and
	// no Result yet is still running. On a fleet message (FleetEntry) it is
	// the message's id.
	ID string `json:"id,omitempty"`
	// Name is the tool's name; for a Task, how it ended.
	Name string `json:"name,omitempty"`
	// Text is the message, the one-line summary of a tool call, or the note.
	Text string `json:"text,omitempty"`
	// Detail is a tool call's full input (a command, a diff).
	Detail string `json:"detail,omitempty"`
	// Output is what a tool call returned.
	Output string `json:"output,omitempty"`
	// Error marks a tool call that failed.
	Error bool `json:"error,omitempty"`
	// TimeMs is when it happened, ms since the epoch; 0 if unknown.
	TimeMs int64 `json:"ts,omitempty"`
	// Images are the images of a User message or a Result.
	Images []Image `json:"images,omitempty"`
	// Color is the color the agent CLI gave the sender of a Message (red,
	// blue, green, yellow, purple, orange, pink, cyan); empty if none.
	Color string `json:"color,omitempty"`
	// Files are the files a Tool call writes (creates, changes or
	// deletes), as the agent names them: absolute, or relative to its
	// working directory.
	Files []string `json:"files,omitempty"`
	// MidTurn marks a message the agent took in while working on a turn,
	// so it starts none of its own.
	MidTurn bool `json:"-"`
}

// Image is an image a transcript holds inline. Line is the offset of its
// line (the reader sets it) and N its index among that line's images; the
// adapter reads it from there (adapter.TranscriptImager).
type Image struct {
	Line int64  `json:"line"`
	N    int    `json:"n"`
	Type string `json:"type,omitempty"` // media type, e.g. image/png
}

// Parser turns one line of a transcript (without its newline) into entries.
// Lines that are not part of the conversation give none.
type Parser func(line []byte) []Entry

// Size limits for entry fields; Clip enforces them.
const (
	MaxText   = 32 << 10
	MaxDetail = 4 << 10
	MaxOutput = 8 << 10
)

// Clip shortens s to at most max bytes, cut on a rune boundary, and says
// how much was left out.
func Clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… (%d more bytes)", len(s)-cut)
}

// Line limits.
const (
	// MaxLine is the longest line parsed; longer ones (mostly inline images)
	// become a note.
	MaxLine = 4 << 20
	// forwardChunk and backwardChunk bound the bytes one read looks at.
	forwardChunk  = 4 << 20
	backwardChunk = 1 << 20
	// maxBackBytes and maxBackEntries bound what BackwardMessages reads
	// looking for messages: a transcript can hold tens of MB of tool output
	// and images between two of them.
	maxBackBytes   = 32 << 20
	maxBackEntries = 1000
)

// Page is a range of complete lines of a transcript.
type Page struct {
	Entries []Entry
	// Start is the offset of the first line read, End the offset just after
	// the last one. The next Forward read starts at End, the next Backward
	// read ends at Start.
	Start, End int64
	// More is set when Forward stopped early: more complete lines follow.
	More bool
}

// Forward reads the complete lines from offset from, which must be the
// start of a line (0, or an End returned before). A file that shrank below
// from (replaced) gives an error wrapping ErrShrunk.
func Forward(path string, from int64, parse Parser) (Page, error) {
	f, size, err := open(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	if from > size {
		return Page{}, fmt.Errorf("%s: %w", path, ErrShrunk)
	}
	return read(f, from, from+forwardChunk, parse)
}

// Backward reads about the last backwardChunk bytes of complete lines that
// end at or before offset before, which must be the start of a line or the
// file size. Page.Start is 0 once the file's first line was read.
func Backward(path string, before int64, parse Parser) (Page, error) {
	f, size, err := open(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	if before > size {
		return Page{}, fmt.Errorf("%s: %w", path, ErrShrunk)
	}
	// Widen the window until it holds the start of a line before `before`
	// (a single line can be longer than the chunk).
	start := before
	for window := int64(backwardChunk); start >= before && before > 0; window *= 2 {
		from := max(0, before-window)
		if start, err = lineStart(f, from, before); err != nil {
			return Page{}, err
		}
		if from == 0 {
			break
		}
	}
	p, err := read(f, start, before, parse)
	p.More = false
	return p, err
}

// BackwardMessages is Backward for a reader who wants more conversation:
// it reads on, a chunk at a time, until the page holds at least n messages
// (what a person, the agent or another agent said, not tool calls), the
// file's start, or maxBackBytes or maxBackEntries.
func BackwardMessages(path string, before int64, n int, parse Parser) (Page, error) {
	p, err := Backward(path, before, parse)
	if err != nil {
		return p, err
	}
	chunks := [][]Entry{p.Entries} // the latest first
	entries, msgs := len(p.Entries), messages(p.Entries)
	for p.Start > 0 && msgs < n && entries < maxBackEntries && p.End-p.Start < maxBackBytes {
		q, err := Backward(path, p.Start, parse)
		if err != nil {
			return p, err
		}
		if q.Start >= p.Start {
			break
		}
		p.Start = q.Start
		chunks = append(chunks, q.Entries)
		entries += len(q.Entries)
		msgs += messages(q.Entries)
	}
	slices.Reverse(chunks)
	p.Entries = slices.Concat(chunks...)
	return p, nil
}

// messages counts the messages among es.
func messages(es []Entry) int {
	n := 0
	for _, e := range es {
		switch e.Kind {
		case User, Assistant, Message:
			n++
		}
	}
	return n
}

// ErrShrunk means the file is shorter than an offset read before.
var ErrShrunk = errors.New("transcript was replaced")

func open(path string) (*os.File, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("%s is not a regular file", path)
	}
	return f, fi.Size(), nil
}

// lineStart returns the first line start at or after from, or limit if no
// line starts in [from, limit).
func lineStart(f *os.File, from, limit int64) (int64, error) {
	if from == 0 {
		return 0, nil
	}
	// A line starts at from if the byte before it ends a line.
	r := bufio.NewReaderSize(io.NewSectionReader(f, from-1, limit-from+1), 64<<10)
	pos := from - 1
	for {
		b, err := r.ReadSlice('\n')
		pos += int64(len(b))
		switch {
		case err == nil:
			return min(pos, limit), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return limit, nil
		default:
			return 0, err
		}
	}
}

// read parses the complete lines that start in [from, stop). A line may
// run past stop; a last line without its newline is left for later.
func read(f *os.File, from, stop int64, parse Parser) (Page, error) {
	p := Page{Start: from, End: from}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return p, err
	}
	r := bufio.NewReaderSize(f, 64<<10)
	var line []byte
	for p.End < stop {
		n, long, complete, err := readLine(r, &line)
		if err != nil {
			return p, err
		}
		if !complete {
			return p, nil
		}
		at := p.End
		p.End += n
		if long {
			p.Entries = append(p.Entries, Entry{Kind: Note, Text: fmt.Sprintf("(an entry of %d KB is too large to show)", n>>10)})
			continue
		}
		if len(line) > 0 {
			es := parse(line)
			for _, e := range es {
				for i := range e.Images {
					e.Images[i].Line = at
				}
			}
			p.Entries = append(p.Entries, es...)
		}
	}
	// Stopped at the chunk limit: tell the caller whether lines follow.
	if _, err := r.Peek(1); err == nil {
		p.More = true
	}
	return p, nil
}

// readLine reads one line into *line (without the newline). It reports the
// bytes consumed, whether the line exceeded MaxLine (its content is then
// dropped), and whether it was complete. An incomplete line consumes
// nothing the caller counts: reading stops there.
func readLine(r *bufio.Reader, line *[]byte) (n int64, long, complete bool, err error) {
	*line = (*line)[:0]
	for {
		b, err := r.ReadSlice('\n')
		n += int64(len(b))
		if !long {
			if len(*line)+len(b) > MaxLine+1 {
				long, *line = true, (*line)[:0]
			} else {
				*line = append(*line, b...)
			}
		}
		switch {
		case err == nil:
			if !long { // a long line's content was dropped: nothing to trim
				*line = trimNewline(*line)
			}
			return n, long, true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return n, long, false, nil
		default:
			return n, long, false, err
		}
	}
}

func trimNewline(b []byte) []byte {
	b = b[:len(b)-1]
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	return b
}

// LineAt reads the line that starts at offset at (without its newline),
// up to max bytes long. ok is false if no complete line of at most max
// bytes starts there.
func LineAt(path string, at int64, max int) (line []byte, ok bool, err error) {
	f, size, err := open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if at < 0 || at >= size {
		return nil, false, nil
	}
	if at > 0 {
		// A line starts at at if the byte before it ends one.
		var b [1]byte
		if _, err := f.ReadAt(b[:], at-1); err != nil {
			return nil, false, err
		}
		if b[0] != '\n' {
			return nil, false, nil
		}
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, at, int64(max)+1), 64<<10)
	for {
		b, err := r.ReadSlice('\n')
		if len(line)+len(b) > max+1 {
			return nil, false, nil
		}
		line = append(line, b...)
		switch {
		case err == nil:
			return trimNewline(line), true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return nil, false, nil // not complete (yet)
		default:
			return nil, false, err
		}
	}
}

// OneLine returns the first non-empty line of s, trimmed.
func OneLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}
