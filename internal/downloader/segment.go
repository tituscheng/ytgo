package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/tituscheng/ytgo/internal/limiter"
)

// SegmentDownloader downloads a single file using multiple concurrent HTTP Range
// requests. It supports resume via a sidecar JSON file and writes directly to
// the destination using WriteAt (pwrite on POSIX) so no temporary fragments are
// needed.
type SegmentDownloader struct {
	Client       *http.Client
	Workers      int   // max concurrent segment fetchers
	ChunkSize    int64 // minimum segment size (default 5 MB)
	MaxChunkSize int64 // maximum segment size (default ~10 MB)
	Progress     ProgressFunc
	BufferPool   *sync.Pool
	Identity     *DownloadIdentity // nil = no resume validation
	Continue     bool              // default true; mirrors --no-continue
	Limiter      *limiter.GlobalLimiter
	totalSize    int64 // discovered file size (used for progress)

	// hosts is the stream URL followed by its backup-host URLs (see
	// fallbackURLs). host indexes the one segments currently use; a segment
	// that keeps failing moves every later segment to the next host.
	hosts []string
	host  atomic.Int32
}

// currentURL returns the host segments should use now, and its index.
func (sd *SegmentDownloader) currentURL(url string) (string, int32) {
	if len(sd.hosts) == 0 {
		return url, 0
	}
	i := sd.host.Load()
	return sd.hosts[i], i
}

// switchHost moves to the host after from, unless another segment already
// moved on. It reports whether there is more than one host to use.
func (sd *SegmentDownloader) switchHost(from int32) bool {
	if len(sd.hosts) < 2 {
		return false
	}
	sd.host.CompareAndSwap(from, (from+1)%int32(len(sd.hosts)))
	return true
}

// NewSegmentDownloader creates a SegmentDownloader with sensible defaults.
func NewSegmentDownloader(client *http.Client) *SegmentDownloader {
	return &SegmentDownloader{
		Client:       client,
		Workers:      4,
		ChunkSize:    defaultMinChunkSize,
		MaxChunkSize: defaultChunkSize,
		Continue:     true,
	}
}

// DownloadToFile fetches url and writes it to destPath using segmented
// downloads. When Workers == 1, segments are downloaded sequentially.
func (sd *SegmentDownloader) DownloadToFile(ctx context.Context, url, destPath string) error {
	if sd.Workers < 1 {
		sd.Workers = 1
	}
	if !sd.Continue {
		_ = os.Remove(destPath)
		_ = os.Remove(resumePath(destPath))
	}
	sd.hosts = append([]string{url}, backupURLs(url)...)
	sd.host.Store(0)

	// Probe server capabilities, on a backup host if the primary refuses.
	var totalSize int64
	var supportsRange bool
	var err error
	for i := range sd.hosts {
		totalSize, supportsRange, err = sd.probe(ctx, sd.hosts[i])
		if err == nil || ctx.Err() != nil {
			sd.host.Store(int32(i))
			break
		}
	}
	sd.totalSize = totalSize
	if err != nil || !supportsRange || totalSize <= 0 {
		return sd.fallback(ctx, url, destPath)
	}

	// Plan segments with bounded chunk sizes
	segments := PlanSegments(totalSize, sd.Workers, sd.ChunkSize, sd.MaxChunkSize)
	if len(segments) <= 1 {
		return sd.fallback(ctx, url, destPath)
	}

	// Load or create resume state
	rs, err := LoadResumeState(destPath)
	if err != nil {
		return fmt.Errorf("load resume state: %w", err)
	}

	// Build expected identity for this download
	expectedCL := int64(0)
	if sd.Identity != nil {
		expectedCL = sd.Identity.ContentLength
	}
	if expectedCL == 0 {
		expectedCL = ParseContentLengthFromURL(url)
	}

	if rs == nil {
		rs = &ResumeState{
			URL:           url,
			DestPath:      destPath,
			FileSize:      totalSize,
			ContentLength: expectedCL,
		}
		if sd.Identity != nil {
			rs.VideoID = sd.Identity.VideoID
			rs.FormatID = sd.Identity.FormatID
		}
	} else if sd.Identity != nil {
		id := *sd.Identity
		id.ContentLength = expectedCL
		if !rs.Validate(id, url, totalSize) {
			// Stale state (wrong format, video, or size). Discard and start fresh.
			rs = &ResumeState{
				URL:           url,
				DestPath:      destPath,
				FileSize:      totalSize,
				VideoID:       sd.Identity.VideoID,
				FormatID:      sd.Identity.FormatID,
				ContentLength: expectedCL,
			}
		} else {
			// Valid state: update ephemeral URL in case it was refreshed
			rs.URL = url
			rs.FileSize = totalSize
		}
	}

	// Determine missing work
	missing := rs.MissingRanges(segments)
	if len(missing) == 0 {
		// Resume state claims complete, but verify the file actually exists
		// and is the expected size. The file may have been renamed or deleted
		// since the resume state was last written (e.g., worker crash).
		if fileSize(destPath) >= totalSize {
			if sd.Progress != nil {
				sd.Progress(totalSize, totalSize)
			}
			return rs.Remove()
		}
		// Stale resume state — file missing or incomplete. Reset and re-download.
		rs = &ResumeState{
			URL:           url,
			DestPath:      destPath,
			FileSize:      totalSize,
			ContentLength: expectedCL,
		}
		if sd.Identity != nil {
			rs.VideoID = sd.Identity.VideoID
			rs.FormatID = sd.Identity.FormatID
		}
		missing = segments
	}

	// Pre-allocate destination file
	if existingSize := fileSize(destPath); existingSize < totalSize {
		if err := preallocate(destPath, totalSize); err != nil {
			return fmt.Errorf("preallocate: %w", err)
		}
	}

	fd, err := os.OpenFile(destPath, os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open dest: %w", err)
	}
	defer fd.Close()

	// Atomic progress tracking. Seed with bytes already on disk so resume
	// reports (completed/total), not a 0→remaining/total climb.
	var missingBytes int64
	for _, seg := range missing {
		missingBytes += seg.Size()
	}
	var completedBytes int64
	if totalSize > missingBytes {
		completedBytes = totalSize - missingBytes
	}
	var downloaded atomic.Int64
	downloaded.Store(completedBytes)
	if sd.Progress != nil && completedBytes > 0 {
		sd.Progress(completedBytes, sd.totalSize)
	}

	if sd.Workers <= 1 {
		// Sequential download
		for _, seg := range missing {
			if err := sd.fetchSegment(ctx, url, seg, fd, &downloaded); err != nil {
				_ = rs.Save()
				return fmt.Errorf("segment download failed: %w", err)
			}
			rs.Completed = append(rs.Completed, seg)
			_ = rs.Save() // periodic save
		}
	} else {
		// Bounded concurrency via semaphore. The send is wrapped in a select
		// so context cancellation never blocks the launch loop (mirrors
		// pipeline.WorkerPool.Submit).
		sem := make(chan struct{}, sd.Workers)
		eg, egctx := errgroup.WithContext(ctx)
		var completedMu sync.Mutex

	launch:
		for _, seg := range missing {
			seg := seg
			select {
			case <-egctx.Done():
				break launch
			case sem <- struct{}{}:
			}
			eg.Go(func() error {
				defer func() { <-sem }()
				if err := sd.fetchSegment(egctx, url, seg, fd, &downloaded); err != nil {
					return err
				}
				completedMu.Lock()
				rs.Completed = append(rs.Completed, seg)
				_ = rs.Save() // periodic save
				completedMu.Unlock()
				return nil
			})
		}

		if downloadErr := eg.Wait(); downloadErr != nil {
			_ = rs.Save()
			return fmt.Errorf("segment download failed: %w", downloadErr)
		}
		if err := ctx.Err(); err != nil {
			_ = rs.Save()
			return err
		}
	}

	_ = fd.Sync()

	// Preallocate sets size to totalSize even when bytes were never written.
	// Re-check that the on-disk size matches the probe so we never hand a
	// sparse/truncated file to the merge stage as "complete".
	if actual := fileSize(destPath); actual != totalSize {
		_ = rs.Save()
		return fmt.Errorf("download size mismatch: got %d want %d bytes", actual, totalSize)
	}

	_ = rs.Remove()
	return nil
}

// probe discovers the file size and whether the server accepts Range.
// googlevideo answers HEAD with 403 while a one-byte GET still returns 206,
// so a refused HEAD is retried as GET bytes=0-0.
func (sd *SegmentDownloader) probe(ctx context.Context, url string) (int64, bool, error) {
	size, supports, err := sd.probeOnce(ctx, http.MethodHead, url, "")
	if err == nil || ctx.Err() != nil {
		return size, supports, err
	}
	var status *StatusError
	if errors.As(err, &status) && (status.StatusCode == http.StatusForbidden || status.StatusCode == http.StatusMethodNotAllowed) {
		return sd.probeOnce(ctx, http.MethodGet, url, "bytes=0-0")
	}
	return 0, false, err
}

func (sd *SegmentDownloader) probeOnce(ctx context.Context, method, url, rng string) (int64, bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, false, err
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := sd.Client.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, false, &StatusError{StatusCode: resp.StatusCode, URL: url}
	}

	var size int64
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		_, _, size = parseContentRange(cr)
	}
	if size <= 0 {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			fmt.Sscanf(cl, "%d", &size)
		}
	}
	supports := resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Accept-Ranges") == "bytes"
	return size, supports, nil
}

// fetchSegment downloads a single byte range and writes it to fd at the
// correct offset using WriteAt.
//
// The full segment must be received: a short body (CDN cut-off, proxy, etc.)
// used to return success while leaving zeros from preallocate in the hole.
// That produced valid-looking files that later failed FFmpeg merge with
// "moov atom not found".
//
// When a response ends early, the bytes already written are kept and the next
// request asks only for the remainder of the segment. Some YouTube CDN nodes
// cut every response off at ~4 MiB; restarting the whole segment would fail
// the same way forever. Attempts that make progress do not use up the retry
// budget; only consecutive attempts that add no bytes do.
//
// A googlevideo edge can refuse part of a file every time (HTTP 503, or a body
// cut off at the same byte) while its backup edge serves it, so each attempt
// that adds no bytes also moves on to the next host.
func (sd *SegmentDownloader) fetchSegment(ctx context.Context, url string, seg ByteRange, fd *os.File, downloaded *atomic.Int64) error {
	var done int64
	failures := 0
	maxFailures := httpRetryAttempts * max(1, len(sd.hosts))
	for {
		rest := ByteRange{Index: seg.Index, StartByte: seg.StartByte + done, EndByte: seg.EndByte}
		hostURL, hostIdx := sd.currentURL(url)
		got, err := sd.fetchSegmentOnce(ctx, hostURL, rest, fd, downloaded)
		done += got
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			downloaded.Add(-done)
			return ctx.Err()
		}
		// A googlevideo edge can answer 403 for a range its backup still
		// serves. One pass over the hosts is enough; an expired URL 403s
		// everywhere and must surface so the caller can re-extract.
		if got == 0 && errors.Is(err, ErrForbidden) && sd.switchHost(hostIdx) {
			failures++
			if failures >= len(sd.hosts) {
				downloaded.Add(-done)
				return err
			}
			continue
		}
		if got > 0 {
			failures = 0
		} else {
			failures++
		}
		if failures >= maxFailures || !isRetryableDownload(err) {
			// The segment is not recorded as complete, so a resume refetches
			// it from its start: drop its bytes from the progress count.
			downloaded.Add(-done)
			return err
		}
		if got == 0 && sd.switchHost(hostIdx) {
			// Try the next host straight away; back off only once every
			// host has failed this range.
			if failures%len(sd.hosts) != 0 {
				continue
			}
		}
		if failures > 0 {
			delay := time.Duration((failures+len(sd.hosts)-1)/max(1, len(sd.hosts))) * 400 * time.Millisecond
			select {
			case <-ctx.Done():
				downloaded.Add(-done)
				return ctx.Err()
			case <-time.After(delay):
			}
		}
	}
}

// fetchSegmentOnce makes one Range request for seg and writes what arrives.
// It returns the bytes written even on error, so the caller can continue
// from there.
func (sd *SegmentDownloader) fetchSegmentOnce(ctx context.Context, url string, seg ByteRange, fd *os.File, downloaded *atomic.Int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", seg.String())

	resp, err := sd.Client.Do(req)
	if err != nil {
		return 0, err
	}

	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return 0, &StatusError{StatusCode: resp.StatusCode, URL: url}
	}
	// 200 OK means the server ignored Range and sent the whole resource.
	// Only safe when this segment is the entire file from offset 0.
	if resp.StatusCode == http.StatusOK && (seg.StartByte != 0 || seg.Size() != sd.totalSize) {
		resp.Body.Close()
		return 0, fmt.Errorf("segment %d: server ignored Range (HTTP 200 for %s)", seg.Index, seg.String())
	}

	// Apply global rate limit (if configured) to the response body.
	// This is the hot path for all real downloads; the legacy writer path
	// already did this via ThrottleReader.
	var body io.ReadCloser = resp.Body
	if sd.Limiter != nil {
		body = sd.Limiter.ThrottleReader(ctx, resp.Body)
	}
	defer body.Close()

	var buf []byte
	if sd.BufferPool != nil {
		buf = sd.BufferPool.Get().([]byte)
		defer sd.BufferPool.Put(buf)
	} else {
		buf = make([]byte, 32*1024)
	}

	want := seg.Size()
	offset := seg.StartByte
	var got int64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			// Never write past the planned segment end (defensive if server
			// sends more than requested).
			if got+int64(n) > want {
				n = int(want - got)
			}
			if n > 0 {
				if _, werr := fd.WriteAt(buf[:n], offset); werr != nil {
					return got, fmt.Errorf("writeat %d: %w", offset, werr)
				}
				offset += int64(n)
				got += int64(n)
				newTotal := downloaded.Add(int64(n))
				if sd.Progress != nil {
					sd.Progress(newTotal, sd.totalSize) // report against global file size
				}
			}
			if got >= want {
				break
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return got, fmt.Errorf("read: %w", err)
		}
	}
	if got != want {
		return got, fmt.Errorf("segment %d short read: got %d want %d bytes (%s)", seg.Index, got, want, seg.String())
	}
	return got, nil
}

// fallback delegates to the standard single-stream downloader using bounded
// chunks. It opens the file for append and uses Downloader.Download directly
// to avoid recursion back into SegmentDownloader.
func (sd *SegmentDownloader) fallback(ctx context.Context, url, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	// A leftover .segments sidecar means dest was preallocated for pwrite and
	// may be a sparse hole-file. Sequential append cannot resume that.
	if _, err := os.Stat(resumePath(destPath)); err == nil {
		_ = os.Remove(destPath)
		_ = os.Remove(resumePath(destPath))
	}
	file, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	d := &Downloader{
		Client:     sd.Client,
		Progress:   sd.Progress,
		BufferPool: sd.BufferPool,
		Limiter:    sd.Limiter,
	}
	return d.Download(ctx, url, file)
}
