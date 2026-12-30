package web

// Files between two fleet daemons go gzipped when that makes them clearly
// smaller: the way there is often a slow one (a tailnet relay), and gzip at
// its fastest keeps up with a gigabit network. Whether it pays is measured
// on pieces of the file, not guessed from its name, so videos, photos and
// archives go as they are.
//
//   - Uploads (fleet cp, a session's file sent on, a dashboard's upload for
//     another machine): a daemon that takes them gzipped says so with its
//     nonce ("accept": "gzip" in GET /api/nonce); older ones get the plain
//     bytes. Signature and size stay those of the file itself.
//   - Files read from another machine (raw.go): asked for with
//     Accept-Encoding, as usual; rawSizeHeader carries the file's size,
//     which the browser wants to know.

import (
	"bufio"
	"compress/gzip"
	"io"
	"net/http"
)

const (
	// samples pieces of sampleSize bytes, spread over a file, tell whether
	// it is worth compressing.
	samples    = 5
	sampleSize = 64 << 10
	// rawSizeHeader is the size of a file whose reply is gzipped.
	rawSizeHeader = "X-Fleet-Size"
)

// countWriter counts what is written to it.
type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

// gzipPays reports whether gzip makes f, of size bytes, at least a
// tenth smaller, judged by samples of it.
func gzipPays(f io.ReaderAt, size int64) bool {
	if size < gzipFrom {
		return false
	}
	var in, out countWriter
	zw, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	buf := make([]byte, min(size, sampleSize))
	last := size - int64(len(buf)) // where the last sample starts
	for i := range int64(samples) {
		n, err := f.ReadAt(buf, last/(samples-1)*i)
		if err != nil && err != io.EOF {
			return false
		}
		// Each on its own: samples of a small file overlap, and would
		// compress as repeats of each other.
		zw.Reset(&out)
		_, _ = zw.Write(buf[:n])
		_ = zw.Close()
		_, _ = in.Write(buf[:n])
		if last == 0 {
			break // that was the whole file
		}
	}
	return out < in-in/10
}

// gzipped reads r gzipped. Closing it ends the compressing.
func gzipped(r io.Reader) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		bw := bufio.NewWriterSize(pw, 64<<10)
		zw, _ := gzip.NewWriterLevel(bw, gzip.BestSpeed)
		_, err := io.Copy(zw, r)
		if err == nil {
			err = zw.Close()
		}
		if err == nil {
			err = bw.Flush()
		}
		pw.CloseWithError(err) // io.EOF if nil
	}()
	return pr
}

// gunzipBody reads a gzipped request body unpacked. It touches the body
// only once read, so after the request's signature was checked.
type gunzipBody struct {
	io.ReadCloser
	zr *gzip.Reader
}

func (b *gunzipBody) Read(p []byte) (int, error) {
	if b.zr == nil {
		zr, err := gzip.NewReader(b.ReadCloser)
		if err != nil {
			return 0, err
		}
		b.zr = zr
	}
	return b.zr.Read(p)
}

// gzipResponse gzips the body written to it. Without one (a 304) it writes
// nothing. Close it at the end.
type gzipResponse struct {
	http.ResponseWriter
	zw *gzip.Writer
}

func (g *gzipResponse) Write(p []byte) (int, error) {
	if g.zw == nil {
		g.zw, _ = gzip.NewWriterLevel(g.ResponseWriter, gzip.BestSpeed)
	}
	return g.zw.Write(p)
}

func (g *gzipResponse) Close() {
	if g.zw != nil {
		_ = g.zw.Close()
	}
}
