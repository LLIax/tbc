package terabox

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"resty.dev/v3"
)

// fakeTeraBox serves the two API calls needed for a download link and the
// file itself with Range support. Hooks allow injecting failures.
type fakeTeraBox struct {
	t    *testing.T
	data []byte
	srv  *httptest.Server

	linkCalls   atomic.Int32
	fileReqs    atomic.Int32
	bytesServed atomic.Int64

	mu sync.Mutex
	// fileHook may handle a file request itself (returning true), e.g. to fail it.
	// gen is the link generation the request was made with.
	fileHook func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool
}

func newFakeTeraBox(t *testing.T, size int) *fakeTeraBox {
	t.Helper()
	f := &fakeTeraBox{t: t, data: make([]byte, size)}
	rand.Read(f.data)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/home/info", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errno":0,"data":{"sign1":"a","sign3":"b","timestamp":1}}`)
	})
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		gen := f.linkCalls.Add(1) - 1
		fmt.Fprintf(w, `{"errno":0,"dlink":[{"fs_id":"42","dlink":"%s/file?gen=%d"}],"file_info":{"size":%d,"filename":"data.bin"}}`,
			f.srv.URL, gen, len(f.data))
	})
	mux.HandleFunc("/file", f.serveFile)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTeraBox) setHook(h func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileHook = h
}

func (f *fakeTeraBox) serveFile(w http.ResponseWriter, r *http.Request) {
	f.fileReqs.Add(1)
	gen, _ := strconv.Atoi(r.URL.Query().Get("gen"))

	var start, end int64
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
		http.Error(w, "range required", http.StatusBadRequest)
		return
	}
	if end >= int64(len(f.data)) {
		end = int64(len(f.data)) - 1
	}

	f.mu.Lock()
	hook := f.fileHook
	f.mu.Unlock()
	if hook != nil && hook(w, r, gen, start, end) {
		return
	}

	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(f.data)))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	n, _ := w.Write(f.data[start : end+1])
	f.bytesServed.Add(int64(n))
}

// writePartial sends the response headers for the full range but only n bytes
// of the body, so the client sees the connection drop mid-transfer.
func (f *fakeTeraBox) writePartial(w http.ResponseWriter, start, end, n int64) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(f.data)))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	n = min(n, end-start+1)
	written, _ := w.Write(f.data[start : start+n])
	f.bytesServed.Add(int64(written))
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	// Returning with fewer bytes than Content-Length makes the server close the connection.
}

func (f *fakeTeraBox) client() *Client {
	return &Client{client: resty.New().SetBaseURL(f.srv.URL), cwd: "/"}
}

func fastRetries(t *testing.T) {
	oldBase, oldMax := retryBaseDelay, maxBackoff
	retryBaseDelay, maxBackoff = time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { retryBaseDelay, maxBackoff = oldBase, oldMax })
}

func testOpts() *DownloadOptions {
	return &DownloadOptions{
		DownloadChunkSize: 64 * 1024,
		MaxConcurrency:    4,
		Retries:           5,
		StallTimeout:      5 * time.Second,
	}
}

func (f *fakeTeraBox) download(t *testing.T, dir string, opts *DownloadOptions) error {
	t.Helper()
	return f.client().Download(context.Background(), []DownloadFile{{
		RemotePath: "/data.bin",
		LocalDir:   dir,
		FileId:     42,
		Size:       int64(len(f.data)),
	}}, nil, opts)
}

func assertDownloaded(t *testing.T, dir string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "data.bin"))
	if err != nil {
		t.Fatalf("reading result: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloaded content differs (got %d bytes, want %d)", len(got), len(want))
	}
	for _, suffix := range []string{partSuffix, stateSuffix} {
		if _, err := os.Stat(filepath.Join(dir, "data.bin"+suffix)); !os.IsNotExist(err) {
			t.Errorf("%s file left behind", suffix)
		}
	}
}

func TestDownloadChunked(t *testing.T) {
	f := newFakeTeraBox(t, 1<<20+123)
	dir := t.TempDir()
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
}

func TestDownloadSingleConnection(t *testing.T) {
	f := newFakeTeraBox(t, 300*1024)
	dir := t.TempDir()
	opts := testOpts()
	opts.MaxConcurrency = 1
	if err := f.download(t, dir, opts); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
	if n := f.fileReqs.Load(); n != 1 {
		t.Errorf("expected 1 request, got %d", n)
	}
}

func TestDownloadEmptyFile(t *testing.T) {
	f := newFakeTeraBox(t, 0)
	dir := t.TempDir()
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
}

func TestDownloadRetriesDroppedConnections(t *testing.T) {
	fastRetries(t)
	f := newFakeTeraBox(t, 512*1024)
	var drops atomic.Int32
	// Every chunk's first two requests break after 10 KiB.
	seen := sync.Map{}
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		key := start / (64 * 1024)
		v, _ := seen.LoadOrStore(key, new(atomic.Int32))
		if v.(*atomic.Int32).Add(1) <= 2 {
			drops.Add(1)
			f.writePartial(w, start, end, 10*1024)
			return true
		}
		return false
	})

	dir := t.TempDir()
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
	if drops.Load() == 0 {
		t.Fatal("no connection was dropped; test is not exercising retries")
	}
	// Retries continue from where they stopped, so hardly anything is fetched twice.
	if served := f.bytesServed.Load(); served != int64(len(f.data)) {
		t.Errorf("served %d bytes for a %d byte file; retries re-downloaded data", served, len(f.data))
	}
}

func TestDownloadResumesAfterFailure(t *testing.T) {
	fastRetries(t)
	f := newFakeTeraBox(t, 1<<20)
	opts := testOpts()
	opts.Retries = 0

	// First run: every request breaks after 20 KiB, and no retries are allowed.
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		f.writePartial(w, start, end, 20*1024)
		return true
	})
	dir := t.TempDir()
	if err := f.download(t, dir, opts); err == nil {
		t.Fatal("expected first run to fail")
	}

	statePath := filepath.Join(dir, "data.bin"+stateSuffix)
	state := loadDownloadState(statePath, 42, int64(len(f.data)))
	if state == nil {
		t.Fatal("no valid state file after failed run")
	}
	saved := state.doneBytes()
	if saved == 0 {
		t.Fatal("state file records no progress")
	}
	if _, err := os.Stat(filepath.Join(dir, "data.bin")); !os.IsNotExist(err) {
		t.Fatal("final file must not exist before the download completes")
	}

	// Second run with a healthy server, different chunk options: the saved layout is used.
	f.setHook(nil)
	f.bytesServed.Store(0)
	opts.DownloadChunkSize = 300 * 1024
	opts.MaxConcurrency = 2
	if err := f.download(t, dir, opts); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
	if served, want := f.bytesServed.Load(), int64(len(f.data))-saved; served != want {
		t.Errorf("second run fetched %d bytes, want %d (only the missing part)", served, want)
	}
}

func TestDownloadRefreshesExpiredLink(t *testing.T) {
	fastRetries(t)
	f := newFakeTeraBox(t, 256*1024)
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		if gen == 0 {
			http.Error(w, "expired", http.StatusForbidden)
			return true
		}
		return false
	})
	dir := t.TempDir()
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
	// One initial link plus exactly one refresh shared by all chunks.
	if n := f.linkCalls.Load(); n != 2 {
		t.Errorf("expected 2 link requests, got %d", n)
	}
}

func TestDownloadRecoversFromStall(t *testing.T) {
	fastRetries(t)
	f := newFakeTeraBox(t, 128*1024)
	var stalled atomic.Bool
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		if stalled.CompareAndSwap(false, true) {
			w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			<-r.Context().Done() // hang until the client gives up
			return true
		}
		return false
	})
	dir := t.TempDir()
	opts := testOpts()
	opts.StallTimeout = 200 * time.Millisecond
	if err := f.download(t, dir, opts); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
}

func TestDownloadRejectsIgnoredRange(t *testing.T) {
	fastRetries(t)
	f := newFakeTeraBox(t, 256*1024)
	// Server ignores Range and always sends the whole file with 200.
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		w.WriteHeader(http.StatusOK)
		w.Write(f.data)
		return true
	})
	dir := t.TempDir()
	opts := testOpts()
	opts.Retries = 1
	err := f.download(t, dir, opts)
	if err == nil || !strings.Contains(err.Error(), "does not support resuming") {
		t.Fatalf("expected range error, got %v", err)
	}
}

func TestDownloadSkipsCompletedFile(t *testing.T) {
	f := newFakeTeraBox(t, 64*1024)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), f.data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	if n := f.linkCalls.Load(); n != 0 {
		t.Errorf("expected no API calls for a finished file, got %d", n)
	}

	// --no-resume downloads it again
	opts := testOpts()
	opts.NoResume = true
	if err := f.download(t, dir, opts); err != nil {
		t.Fatal(err)
	}
	if n := f.linkCalls.Load(); n != 1 {
		t.Errorf("expected a fresh download with NoResume, got %d link calls", n)
	}
}

func TestDownloadIgnoresStateOfOtherFile(t *testing.T) {
	f := newFakeTeraBox(t, 200*1024)
	dir := t.TempDir()
	// A partial download of a different remote file (other fs_id) with the same name.
	stale := newDownloadState("/data.bin", 7, int64(len(f.data)), 64*1024, 4)
	for i := range stale.Chunks {
		stale.Chunks[i].Done = stale.Chunks[i].length()
	}
	if err := stale.save(filepath.Join(dir, "data.bin"+stateSuffix)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.bin"+partSuffix), make([]byte, len(f.data)), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
}

func TestPlanChunks(t *testing.T) {
	cases := []struct {
		size, chunk, conc int64
		want              int
	}{
		{0, 10, 4, 0},
		{100, 10, 1, 1},
		{100, 10, 4, 10},
		{101, 10, 4, 11},
		{5, 10, 4, 1},
	}
	for _, c := range cases {
		chunks := planChunks(c.size, c.chunk, c.conc)
		if len(chunks) != c.want {
			t.Errorf("planChunks(%d,%d,%d): %d chunks, want %d", c.size, c.chunk, c.conc, len(chunks), c.want)
			continue
		}
		s := &downloadState{Version: stateVersion, FileId: 1, Size: c.size, Chunks: chunks}
		if !s.valid(1, c.size) {
			t.Errorf("planChunks(%d,%d,%d): chunks do not cover the file: %+v", c.size, c.chunk, c.conc, chunks)
		}
	}
}

func TestDownloadCancelSavesProgress(t *testing.T) {
	f := newFakeTeraBox(t, 1<<20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Send part of each range, then hang; cancel once data has arrived (like Ctrl+C).
	var once sync.Once
	f.setHook(func(w http.ResponseWriter, r *http.Request, gen int, start, end int64) bool {
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		n, _ := w.Write(f.data[start : start+16*1024])
		f.bytesServed.Add(int64(n))
		w.(http.Flusher).Flush()
		once.Do(func() { time.AfterFunc(100*time.Millisecond, cancel) })
		<-r.Context().Done()
		return true
	})

	dir := t.TempDir()
	err := f.client().Download(ctx, []DownloadFile{{
		RemotePath: "/data.bin", LocalDir: dir, FileId: 42, Size: int64(len(f.data)),
	}}, nil, testOpts())
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("expected interrupted error, got %v", err)
	}

	state := loadDownloadState(filepath.Join(dir, "data.bin"+stateSuffix), 42, int64(len(f.data)))
	if state == nil || state.doneBytes() == 0 {
		t.Fatalf("progress was not saved on cancel: %+v", state)
	}

	f.setHook(nil)
	if err := f.download(t, dir, testOpts()); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, dir, f.data)
}
