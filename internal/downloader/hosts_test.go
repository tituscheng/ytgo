package downloader

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFallbackURLs(t *testing.T) {
	const q = "expire=1&mn=sn-nx57ynz7%2Csn-nx57ynsk&mvi=5&fvip=4&sig=AbC%3D%3D"
	got := fallbackURLs("https://rr5---sn-nx57ynz7.googlevideo.com/videoplayback?" + q)
	require.Equal(t, []string{
		"https://rr5---sn-nx57ynsk.googlevideo.com/videoplayback?" + q + "&fallback_count=1",
	}, got)

	// No mvi: reuse the primary host's replica number.
	got = fallbackURLs("https://rr3---sn-a.googlevideo.com/videoplayback?mn=sn-a,sn-b,sn-c")
	require.Equal(t, []string{
		"https://rr3---sn-b.googlevideo.com/videoplayback?mn=sn-a,sn-b,sn-c&fallback_count=1",
		"https://rr3---sn-c.googlevideo.com/videoplayback?mn=sn-a,sn-b,sn-c&fallback_count=2",
	}, got)

	require.Nil(t, fallbackURLs("https://rr5---sn-a.googlevideo.com/videoplayback?mn=sn-a&mvi=5"))
	require.Nil(t, fallbackURLs("https://example.com/videoplayback?mn=sn-a,sn-b&mvi=5"))
	require.Nil(t, fallbackURLs("://bad"))
}

// A googlevideo edge can answer one block of a file with HTTP 503 every time
// (and cut off any range that runs into it) while its backup edge serves it.
// The download must move to the backup host and finish intact.
func TestSegmentSwitchesToBackupHost(t *testing.T) {
	const size = 23*1024*1024 + 77
	const badStart, badEnd = 12 * 1024 * 1024, 14 * 1024 * 1024
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i%250) + 1
	}

	serve := func(broken bool, hits *atomic.Int64) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method == http.MethodHead {
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
				w.WriteHeader(http.StatusOK)
				return
			}
			var start, end int
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
			if end >= size {
				end = size - 1
			}
			if broken && start >= badStart && start < badEnd {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			body := content[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			w.WriteHeader(http.StatusPartialContent)
			if broken && start < badStart && end >= badStart {
				// Cut off where the bad block begins, then drop the connection.
				w.Write(body[:badStart-start])
				w.(http.Flusher).Flush()
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					conn.Close()
				}
				return
			}
			w.Write(body)
		}
	}
	var primaryHits, backupHits atomic.Int64
	primary := httptest.NewServer(serve(true, &primaryHits))
	t.Cleanup(primary.Close)
	backup := httptest.NewServer(serve(false, &backupHits))
	t.Cleanup(backup.Close)

	orig := backupURLs
	backupURLs = func(string) []string { return []string{backup.URL} }
	t.Cleanup(func() { backupURLs = orig })

	for _, workers := range []int{1, 3} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			primaryHits.Store(0)
			backupHits.Store(0)
			dest := filepath.Join(t.TempDir(), "out.bin.part")
			sd := NewSegmentDownloader(http.DefaultClient)
			sd.Workers = workers

			require.NoError(t, sd.DownloadToFile(context.Background(), primary.URL, dest))
			got, err := os.ReadFile(dest)
			require.NoError(t, err)
			require.Equal(t, content, got)
			require.Positive(t, primaryHits.Load())
			require.Positive(t, backupHits.Load())
		})
	}
}

// googlevideo answers HEAD with 403 and refuses a large Range on one edge
// while the backup edge serves it. The download must follow that edge.
func TestSegment403SwitchesToBackupHost(t *testing.T) {
	const size = 11 * 1024 * 1024
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i%250) + 1
	}

	serve := func(refuseLarge bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var start, end int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || start >= size {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			if end >= size {
				end = size - 1
			}
			if refuseLarge && end-start+1 > 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			body := content[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
		}
	}

	primary := httptest.NewServer(serve(true))
	t.Cleanup(primary.Close)
	backup := httptest.NewServer(serve(false))
	t.Cleanup(backup.Close)

	orig := backupURLs
	backupURLs = func(string) []string { return []string{backup.URL} }
	t.Cleanup(func() { backupURLs = orig })

	for _, workers := range []int{1, 3} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out.bin.part")
			sd := NewSegmentDownloader(primary.Client())
			sd.Workers = workers
			require.NoError(t, sd.DownloadToFile(context.Background(), primary.URL, dest))
			got, err := os.ReadFile(dest)
			require.NoError(t, err)
			require.Equal(t, content, got)
		})
	}
}

// Without a backup host, a block the server always refuses still fails the
// download (no endless retry loop).
func TestSegmentPersistent503Fails(t *testing.T) {
	const size = 12 * 1024 * 1024
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	sd := NewSegmentDownloader(srv.Client())
	sd.Workers = 1
	err := sd.DownloadToFile(context.Background(), srv.URL, filepath.Join(t.TempDir(), "out.part"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "503")
}
