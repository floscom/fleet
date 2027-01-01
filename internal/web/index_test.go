package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A read stops at its limit and goes on there next time; an image returned
// later still has its call.
func TestIndexGoesOn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "t.jsonl")
	text := "call c1 shot.png\n" + strings.Repeat(strings.Repeat("z", 1<<20)+"\n", 12) + "result c1 x\n"
	os.WriteFile(file, []byte(text), 0o600)
	c := Chat{Path: file, Parse: mediaParser}
	ix := (&indexCache{}).of(file)
	if err := ix.read(c, 1); err != nil || !ix.more || ix.end == 0 || len(ix.media) != 0 {
		t.Fatalf("first read: end %d, more %v, %d images, %v", ix.end, ix.more, len(ix.media), err)
	}
	for i := 0; ix.more && i < 50; i++ {
		if err := ix.read(c, 1); err != nil {
			t.Fatal(err)
		}
	}
	if ix.end != int64(len(text)) || len(ix.media) != 1 || ix.media[0].Text != "shot.png" {
		t.Fatalf("end %d of %d, media %+v", ix.end, len(text), ix.media)
	}
	if got := ix.mediaFrom(ix.media[0].Line); len(got) != 1 {
		t.Errorf("from its line: %v", got)
	}
	if got := ix.mediaFrom(ix.end); got == nil || len(got) != 0 {
		t.Errorf("from the end: %#v", got)
	}
	// Shrunk: read from the start.
	os.WriteFile(file, []byte("user x\n"), 0o600)
	if err := ix.read(c, 1); err != nil || ix.end != 7 || len(ix.media) != 1 || ix.media[0].From != "user" {
		t.Fatalf("shrunk: %+v %v", ix.media, err)
	}
}
