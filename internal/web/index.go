package web

// What the Files and Media tabs need from a transcript: the files its tool
// calls wrote and its images. A transcript full of images takes seconds to
// read, so what was read is remembered and only the lines added since are
// read again.

import (
	"errors"
	"io/fs"
	"sort"
	"sync"

	"fleet/internal/transcript"
)

// keepIndexes is how many transcripts' indexes are remembered.
const keepIndexes = 64

type indexCache struct {
	mu   sync.Mutex
	m    map[string]*index // by transcript path
	tick int64
}

type index struct {
	used int64 // indexCache.tick when last asked for

	mu   sync.Mutex
	end  int64 // offset after the lines read
	more bool  // lines follow end
	// files maps each path written, as the agent named it, to when it was
	// last written (ms; 0 if unknown).
	files map[string]int64
	// media are the images, oldest first.
	media []Media
	// calls are the tool calls by ID, for the images they return.
	calls map[string]call
}

// call is a tool call: its name and one-line summary.
type call struct{ name, text string }

// of returns the index of the transcript at path, empty if it is new.
func (ic *indexCache) of(path string) *index {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	if ic.m == nil {
		ic.m = map[string]*index{}
	}
	ix := ic.m[path]
	if ix == nil {
		ix = &index{}
		ix.reset()
		ic.m[path] = ix
	}
	ic.tick++
	ix.used = ic.tick
	for len(ic.m) > keepIndexes {
		var old string
		for k, v := range ic.m {
			if old == "" || v.used < ic.m[old].used {
				old = k
			}
		}
		delete(ic.m, old)
	}
	return ix
}

// files returns the files the tool calls in c's transcript wrote, mapped
// to when each was last written. The map is a copy.
func (ic *indexCache) files(c Chat) (map[string]int64, error) {
	if c.Path == "" || c.Parse == nil {
		return nil, nil
	}
	ix := ic.of(c.Path)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if err := ix.read(c, filesScan); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := make(map[string]int64, len(ix.files))
	for p, ms := range ix.files {
		out[p] = ms
	}
	return out, nil
}

func (ix *index) reset() {
	ix.end, ix.more, ix.media = 0, false, nil
	ix.files, ix.calls = map[string]int64{}, map[string]call{}
}

// read reads the transcript on from where the last read ended, up to about
// limit bytes. One that shrank is read from its start; one that is gone
// leaves the index empty. ix.mu is held.
func (ix *index) read(c Chat, limit int64) error {
	err := ix.scan(c, limit)
	if errors.Is(err, transcript.ErrShrunk) {
		ix.reset()
		err = ix.scan(c, limit)
	}
	if errors.Is(err, fs.ErrNotExist) {
		ix.reset()
	}
	return err
}

func (ix *index) scan(c Chat, limit int64) error {
	from := ix.end
	for {
		p, err := transcript.Forward(c.Path, ix.end, c.Parse)
		if err != nil {
			return err
		}
		ix.end, ix.more = p.End, p.More
		for _, e := range p.Entries {
			ix.add(e)
		}
		if !p.More || ix.end-from >= limit {
			return nil
		}
	}
}

func (ix *index) add(e transcript.Entry) {
	for _, f := range e.Files {
		if f != "" {
			ix.files[f] = max(ix.files[f], e.TimeMs)
		}
	}
	if e.Kind == transcript.Tool && e.ID != "" {
		ix.calls[e.ID] = call{e.Name, e.Text}
	}
	if len(e.Images) == 0 {
		return
	}
	md := Media{TimeMs: e.TimeMs, From: "tool"}
	switch e.Kind {
	case transcript.User:
		md.From = "user"
	case transcript.Result:
		call := ix.calls[e.ID]
		md.Tool, md.Text = call.name, call.text
	default:
		md.Tool, md.Text = e.Name, e.Text
	}
	for _, im := range e.Images {
		md.Image = im
		ix.media = append(ix.media, md)
	}
}

// mediaFrom returns the images in the lines from offset from on.
func (ix *index) mediaFrom(from int64) []Media {
	i := sort.Search(len(ix.media), func(i int) bool { return ix.media[i].Line >= from })
	return append([]Media{}, ix.media[i:]...)
}
