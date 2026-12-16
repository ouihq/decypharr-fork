package manager

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/sirrobot01/decypharr/pkg/storage"
)

// WriteFile streams one library file into w, from usenet or the debrid link.
func (m *Manager) WriteFile(ctx context.Context, f *storage.File, w io.Writer) error {
	entry, err := m.GetEntry(f.InfoHash)
	if err != nil {
		return err
	}
	if entry.IsNZB() {
		if m.usenet == nil {
			return fmt.Errorf("usenet is not configured")
		}
		return m.usenet.Download(ctx, f.InfoHash, f.Name, w, nil)
	}

	link, err := m.downloader.resolveLinkWithRetry(ctx, entry, f.Name)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.DownloadLink, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	want := http.StatusOK
	if f.ByteRange != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", f.ByteRange[0], f.ByteRange[1]))
		want = http.StatusPartialContent
	}
	resp, err := m.streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("debrid returned %s", resp.Status)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}
