// Package speedtest measures a machine's internet connection, down and up,
// against Cloudflare's speed test endpoints. It sends and receives only
// filler bytes.
package speedtest

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Result is a measurement, in bits per second.
type Result struct {
	Down, Up float64
}

// Tester measures against URL. The zero value of a field takes its default.
type Tester struct {
	// URL serves GET /__down?bytes=N and POST /__up.
	URL string
	// Window is how long new requests are started for, each direction.
	Window time.Duration
	// Streams run side by side: one TCP connection rarely fills a link.
	Streams int
	// MaxDown and MaxUp bound the bytes a test moves, so that a fast link
	// does not cost gigabytes a day.
	MaxDown, MaxUp int64
}

// Default is Cloudflare's service, five seconds and at most 100 MB down
// and 50 MB up.
var Default = Tester{URL: "https://speed.cloudflare.com", Window: 5 * time.Second, Streams: 4, MaxDown: 100e6, MaxUp: 50e6}

// Run measures down, then up.
func (t Tester) Run(ctx context.Context) (Result, error) {
	// HTTP/1.1 only: HTTP/2 would put every stream on one connection.
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConnsPerHost: t.Streams,
		DisableCompression:  true,
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}

	var r Result
	var err error
	// The requests stay well under what Cloudflare accepts in one.
	if r.Down, err = t.measure(ctx, t.MaxDown, 500e3, 25e6, func(ctx context.Context, n int64, got func(int64)) error {
		return t.down(ctx, c, n, got)
	}); err != nil {
		return Result{}, fmt.Errorf("download: %w", err)
	}
	if r.Up, err = t.measure(ctx, t.MaxUp, 250e3, 8e6, func(ctx context.Context, n int64, got func(int64)) error {
		return t.up(ctx, c, n, got)
	}); err != nil {
		return Result{}, fmt.Errorf("upload: %w", err)
	}
	return r, nil
}

// measure runs do on every stream with ever larger requests until Window
// is over or limit bytes are asked for, and returns the bits per second
// got told of.
func (t Tester) measure(ctx context.Context, limit, size, maxSize int64,
	do func(ctx context.Context, n int64, got func(int64)) error,
) (float64, error) {
	// A slow link's last requests may run past the window, not for ever.
	ctx, cancel := context.WithTimeout(ctx, 3*t.Window+5*time.Second)
	defer cancel()
	// Open the connections before the clock runs.
	var wg sync.WaitGroup
	for range t.Streams {
		wg.Go(func() { _ = do(ctx, 0, func(int64) {}) })
	}
	wg.Wait()

	var moved, asked atomic.Int64
	var last atomic.Int64 // when bytes last came, since start
	var failed atomic.Pointer[error]
	start := time.Now()
	got := func(n int64) {
		moved.Add(n)
		last.Store(int64(time.Since(start)))
	}
	for range t.Streams {
		wg.Go(func() {
			size := size
			for time.Since(start) < t.Window && ctx.Err() == nil {
				n := min(size, limit-asked.Load())
				if n <= 0 {
					return
				}
				asked.Add(n)
				began := time.Now()
				if err := do(ctx, n, got); err != nil {
					failed.Store(&err)
					return
				}
				if time.Since(began) < t.Window/8 {
					size = min(2*size, maxSize)
				}
			}
		})
	}
	wg.Wait()
	bytes, took := moved.Load(), time.Duration(last.Load())
	if bytes == 0 || took <= 0 {
		if err := failed.Load(); err != nil {
			return 0, *err
		}
		return 0, fmt.Errorf("nothing came through")
	}
	return float64(bytes) * 8 / took.Seconds(), nil
}

// down asks for n bytes, telling got of them as they come.
func (t Tester) down(ctx context.Context, c *http.Client, n int64, got func(int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL+"/__down?bytes="+strconv.FormatInt(n, 10), nil)
	if err != nil {
		return err
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", req.URL.Host, res.Status)
	}
	buf := make([]byte, 64<<10)
	for {
		read, err := res.Body.Read(buf)
		if read > 0 {
			got(int64(read))
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// up sends n bytes, and tells got of them once they arrived: what is only
// written sits in buffers.
func (t Tester) up(ctx context.Context, c *http.Client, n int64, got func(int64)) error {
	var body io.Reader = http.NoBody
	if n > 0 {
		body = io.LimitReader(zeros{}, n)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL+"/__up", body)
	if err != nil {
		return err
	}
	req.ContentLength = n
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", req.URL.Host, res.Status)
	}
	got(n)
	return nil
}
