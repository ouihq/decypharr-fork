package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	grab "github.com/cavaliergopher/grab/v3"
	"github.com/sourcegraph/conc/pool"
)

const (
	segmentCount       = 8 // parallel connections per file
	segmentStateSuffix = ".segments"
	segmentSaveEvery   = 5 * time.Second
	segmentRetries     = 5
)

// segmentMinSize and segmentChunkSize are vars so tests can use small files.
var (
	segmentMinSize   = int64(64 << 20)
	segmentChunkSize = int64(32 << 20)
)

// segmentChunks is how many chunks a file is cut into. Workers pull chunks
// from a shared queue, so a slow connection never leaves the others idle at the end.
func segmentChunks(size int64) int {
	return int(max((size+segmentChunkSize-1)/segmentChunkSize, 1))
}

// segmentState is saved next to the file so an interrupted download continues
// where each segment stopped, also after a crash or container restart.
type segmentState struct {
	Size int64   `json:"size"`
	Done []int64 `json:"done"` // bytes finished per chunk
}

// segmentBounds splits size into n near-equal [start, end) ranges.
func segmentBounds(size int64, n int) [][2]int64 {
	out := make([][2]int64, n)
	step := size / int64(n)
	for i := range out {
		out[i] = [2]int64{int64(i) * step, int64(i+1) * step}
	}
	out[n-1][1] = size
	return out
}

// probeSize returns the file size when the server supports byte ranges.
func (d *Downloader) probeSize(ctx context.Context, url string) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("User-Agent", "Decypharr[QBitTorrent]")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := d.manager.streamClient.Do(req)
	if err != nil {
		return 0, false
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Accept-Ranges") != "bytes" || resp.ContentLength <= 0 {
		return 0, false
	}
	return resp.ContentLength, true
}

func loadSegmentState(path string) *segmentState {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st segmentState
	if json.Unmarshal(raw, &st) != nil || len(st.Done) != segmentChunks(st.Size) {
		return nil
	}
	return &st
}

// saveSegmentState syncs the file first, so the saved offsets never claim
// bytes that were still only in the page cache.
func saveSegmentState(f *os.File, path string, st *segmentState, done []int64) error {
	if err := f.Sync(); err != nil {
		return err
	}
	snapshot := segmentState{Size: st.Size, Done: done}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func snapshotDone(done []int64) []int64 {
	out := make([]int64, len(done))
	for i := range done {
		out[i] = atomic.LoadInt64(&done[i])
	}
	return out
}

// segmentedDownload fetches a large file over several connections. handled is
// false when the plain grab path should be used: small file, no range support,
// or a partial file from the old sequential path that grab can resume.
func (d *Downloader) segmentedDownload(ctx context.Context, downloadURL, filename string, progress func(int64, int64)) (handled bool, err error) {
	statePath := filename + segmentStateSuffix
	st := loadSegmentState(statePath)
	if st == nil {
		if _, statErr := os.Stat(filename); statErr == nil {
			return false, nil
		}
	}
	size, ok := d.probeSize(ctx, downloadURL)
	if !ok || size < segmentMinSize {
		return false, nil
	}
	if st != nil && st.Size != size {
		st = nil
	}

	if err := os.MkdirAll(filepath.Dir(filename), os.ModePerm); err != nil {
		return true, err
	}
	f, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return true, err
	}
	defer f.Close()
	if info, statErr := f.Stat(); st == nil || statErr != nil || info.Size() != size {
		// shortcut: a missing or resized file restarts from zero, trusting no old state
		st = &segmentState{Size: size, Done: make([]int64, segmentChunks(size))}
		if err := f.Truncate(size); err != nil {
			return true, err
		}
	}

	bounds := segmentBounds(size, segmentChunks(size))
	done := append([]int64(nil), st.Done...)
	limiter := d.rateLimiter()

	fetch := func(ctx context.Context, i int) error {
		start, end := bounds[i][0]+atomic.LoadInt64(&done[i]), bounds[i][1]
		if start >= end {
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "Decypharr[QBitTorrent]")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
		resp, err := d.manager.streamClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent {
			return grab.StatusCodeError(resp.StatusCode)
		}
		cr := resp.Header.Get("Content-Range")
		if want := "bytes " + strconv.FormatInt(start, 10) + "-"; len(cr) < len(want) || cr[:len(want)] != want {
			return fmt.Errorf("segment %d: unexpected Content-Range %q", i, cr)
		}

		buf := make([]byte, localDownloadBufferSize)
		for start < end {
			n, readErr := resp.Body.Read(buf[:min(int64(len(buf)), end-start)])
			if n > 0 {
				if err := limiter.WaitN(ctx, n); err != nil {
					return err
				}
				if _, err := f.WriteAt(buf[:n], start); err != nil {
					return err
				}
				start += int64(n)
				atomic.AddInt64(&done[i], int64(n))
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) && start < end {
					return io.ErrUnexpectedEOF
				}
				if !errors.Is(readErr, io.EOF) {
					return readErr
				}
			}
		}
		return nil
	}

	// A chunk retries on its own first, so one dropped connection doesn't
	// stop every other worker and restart the whole file.
	chunk := func(ctx context.Context, i int) error {
		delay := 500 * time.Millisecond
		for attempt := 1; ; attempt++ {
			err := fetch(ctx, i)
			if err == nil || attempt == segmentRetries || !isRetryableDownloadError(err) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay *= 2
		}
	}

	var next atomic.Int64
	p := pool.New().WithContext(ctx).WithCancelOnError().WithFirstError()
	for range min(segmentCount, len(bounds)) {
		p.Go(func(ctx context.Context) error {
			for i := int(next.Add(1) - 1); i < len(bounds); i = int(next.Add(1) - 1) {
				if err := chunk(ctx, i); err != nil {
					return err
				}
			}
			return nil
		})
	}
	result := make(chan error, 1)
	go func() { result <- p.Wait() }()

	total := func() (sum int64) {
		for i := range done {
			sum += atomic.LoadInt64(&done[i])
		}
		return sum
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	lastSave, last, lastAt := time.Now(), total(), time.Now()
	for {
		select {
		case <-tick.C:
			now, cur := time.Now(), total()
			progress(cur, int64(float64(cur-last)/now.Sub(lastAt).Seconds()))
			last, lastAt = cur, now
			if now.Sub(lastSave) >= segmentSaveEvery {
				_ = saveSegmentState(f, statePath, st, snapshotDone(done))
				lastSave = now
			}
		case err := <-result:
			progress(total(), 0)
			if err != nil {
				_ = saveSegmentState(f, statePath, st, snapshotDone(done))
				return true, err
			}
			if err := f.Sync(); err != nil {
				return true, err
			}
			_ = os.Remove(statePath)
			return true, nil
		}
	}
}
