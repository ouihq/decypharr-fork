package manager

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
)

func newSegmentTestDownloader(t *testing.T, payload []byte) (*Downloader, string, *atomic.Int32) {
	t.Helper()
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	old := segmentMinSize
	oldChunk := segmentChunkSize
	segmentMinSize, segmentChunkSize = 1<<20, 256<<10
	t.Cleanup(func() { segmentMinSize, segmentChunkSize = old, oldChunk })

	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	t.Cleanup(server.Close)
	d := &Downloader{
		manager: &Manager{ctx: t.Context(), streamClient: server.Client()},
		logger:  zerolog.Nop(),
	}
	return d, server.URL, &gets
}

func TestSegmentedDownloadUsesParallelRanges(t *testing.T) {
	payload := bytes.Repeat([]byte("segment-data-0123456789"), 1<<17) // ~3MB
	d, url, gets := newSegmentTestDownloader(t, payload)
	dest := filepath.Join(t.TempDir(), "movie.mkv")

	var last atomic.Int64
	if err := d.localDownloader(context.Background(), url, dest, nil, func(delta, _ int64) { last.Add(delta) }); err != nil {
		t.Fatalf("localDownloader() error = %v", err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded %d bytes, want %d identical", len(got), len(payload))
	}
	if want := int32(segmentChunks(int64(len(payload)))); gets.Load() != want {
		t.Fatalf("GET requests = %d, want one per chunk (%d)", gets.Load(), want)
	}
	if last.Load() != int64(len(payload)) {
		t.Fatalf("reported %d bytes, want %d", last.Load(), len(payload))
	}
	if _, err := os.Stat(dest + segmentStateSuffix); !os.IsNotExist(err) {
		t.Fatalf("state file should be gone after success")
	}
}

func TestSegmentedDownloadResumesFromSavedState(t *testing.T) {
	payload := bytes.Repeat([]byte("resume-me-0123456789"), 1<<17)
	d, url, gets := newSegmentTestDownloader(t, payload)
	dest := filepath.Join(t.TempDir(), "movie.mkv")

	// pretend a crash left the first half of every segment on disk
	size := int64(len(payload))
	bounds := segmentBounds(size, segmentChunks(size))
	partial := make([]byte, size)
	st := segmentState{Size: size, Done: make([]int64, len(bounds))}
	for i, b := range bounds {
		half := (b[1] - b[0]) / 2
		copy(partial[b[0]:b[0]+half], payload[b[0]:b[0]+half])
		st.Done[i] = half
	}
	if err := os.WriteFile(dest, partial, 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(dest, os.O_RDWR, 0)
	if err := saveSegmentState(f, dest+segmentStateSuffix, &st, st.Done); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var fetched atomic.Int64
	if err := d.localDownloader(context.Background(), url, dest, nil, func(delta, _ int64) { fetched.Add(delta) }); err != nil {
		t.Fatalf("localDownloader() error = %v", err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Fatal("resumed file differs from payload")
	}
	if want := int32(segmentChunks(int64(len(payload)))); gets.Load() != want {
		t.Fatalf("GET requests = %d, want one per chunk (%d)", gets.Load(), want)
	}
}

func TestSegmentedDownloadRetriesAFailedChunk(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	old, oldChunk := segmentMinSize, segmentChunkSize
	segmentMinSize, segmentChunkSize = 1<<20, 256<<10
	t.Cleanup(func() { segmentMinSize, segmentChunkSize = old, oldChunk })

	payload := bytes.Repeat([]byte("retry-chunk-0123456789"), 1<<17)
	var failed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && failed.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	t.Cleanup(server.Close)
	d := &Downloader{manager: &Manager{ctx: t.Context(), streamClient: server.Client()}, logger: zerolog.Nop()}

	dest := filepath.Join(t.TempDir(), "movie.mkv")
	handled, err := d.segmentedDownload(context.Background(), server.URL, dest, func(int64, int64) {})
	if !handled || err != nil {
		t.Fatalf("segmentedDownload() = %v, %v; want the chunk retried in place", handled, err)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, payload) {
		t.Fatal("downloaded file differs from payload")
	}
}
