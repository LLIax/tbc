package terabox

import (
	"context"
	"crypto/rc4"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sync/atomic"
	"tbc/internal/util"
	"time"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/sync/errgroup"
)

type DownloadOptions struct {
	DownloadChunkSize int64
	MaxConcurrency    int64
	// Retries is how many consecutive failed attempts (without any progress)
	// a chunk may have before the file is given up.
	Retries int
	// StallTimeout aborts and retries a connection that delivers no data for this long.
	StallTimeout time.Duration
	// NoResume ignores partial downloads and existing files and starts from scratch.
	NoResume bool
}

const (
	defaultChunkSize    = 50 * 1024 * 1024
	defaultStallTimeout = 60 * time.Second
	stateSaveInterval   = 2 * time.Second
)

func (o DownloadOptions) withDefaults() DownloadOptions {
	if o.DownloadChunkSize <= 0 {
		o.DownloadChunkSize = defaultChunkSize
	}
	if o.MaxConcurrency < 1 {
		o.MaxConcurrency = 1
	}
	if o.Retries < 0 {
		o.Retries = 0
	}
	if o.StallTimeout <= 0 {
		o.StallTimeout = defaultStallTimeout
	}
	return o
}

type homeInfo struct {
	Errno  int    `json:"errno"`
	Errmsg string `json:"errmsg"`
	Data   struct {
		Username  string `json:"username"`
		Uk        string `json:"uk"`
		Sign1     string `json:"sign1"`
		Timestamp int    `json:"timestamp"`
		Sign3     string `json:"sign3"`
	} `json:"data"`
}

type downloadInfo struct {
	Errno int `json:"errno"`
	Dlink []struct {
		FsID  string `json:"fs_id"`
		Dlink string `json:"dlink"`
	} `json:"dlink"`
	FileInfo struct {
		Size     int    `json:"size"`
		Filename string `json:"filename"`
	} `json:"file_info"`
}

type DownloadLink struct {
	Dlink    string
	FileName string
	FileSize int
}

func (c *Client) getHomeInfo() (*homeInfo, error) {
	body, err := util.GetResponse(c.client.R().
		SetQueryParams(map[string]string{
			"app_id":  appId,
			"jsToken": c.jsToken,
		}).
		Get("/api/home/info"))
	if err != nil {
		return nil, fmt.Errorf("failed to get list: %w", err)
	}

	var info homeInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("failed to parse home info: %w", err)
	}
	if info.Errno != 0 {
		return nil, fmt.Errorf("failed to get home info (errno: %d)", info.Errno)
	}

	return &info, nil
}

// GetDownloadLink resolves remotePath to its fs_id and returns a fresh download link.
func (c *Client) GetDownloadLink(remotePath string) (*DownloadLink, error) {
	fileId, err := c.lookupFileId(remotePath)
	if err != nil {
		return nil, err
	}
	return c.getDownloadLinkById(fileId)
}

// lookupFileId finds the fs_id of a remote file by listing its parent directory.
func (c *Client) lookupFileId(remotePath string) (uint64, error) {
	remotePath = util.GetAbsPath(c.cwd, remotePath)
	if remotePath == "/" {
		return 0, fmt.Errorf("cannot download root directory")
	}

	files, err := c.List(ListOptions{RemoteDir: path.Dir(remotePath)})
	if err != nil {
		return 0, err
	}
	for _, file := range files {
		if file.Name == path.Base(remotePath) {
			if file.IsDir != 0 {
				return 0, fmt.Errorf("%s: is a directory", remotePath)
			}
			return file.FileId, nil
		}
	}
	return 0, fmt.Errorf("%s: no such file", remotePath)
}

func (c *Client) getDownloadLinkById(fileId uint64) (*DownloadLink, error) {
	if fileId == 0 {
		return nil, fmt.Errorf("invalid file id")
	}

	info, err := c.getHomeInfo()
	if err != nil {
		return nil, err
	}

	// calculate RC4 (plaintext: sign1, key: sign3)
	cipher, err := rc4.NewCipher([]byte(info.Data.Sign3))
	if err != nil {
		return nil, fmt.Errorf("failed to compute download sign: %w", err)
	}
	sign1Bytes := []byte(info.Data.Sign1)
	ct := make([]byte, len(sign1Bytes))
	cipher.XORKeyStream(ct, sign1Bytes)
	sign := base64.StdEncoding.EncodeToString(ct)

	body, err := util.GetResponse(c.client.R().
		SetQueryParams(map[string]string{
			"app_id":     appId,
			"jsToken":    c.jsToken,
			"bdstoken":   c.bdsToken,
			"need_speed": "0",
			"fidlist":    fmt.Sprintf("[%d]", fileId),
			"type":       "dlink",
			"vip":        "2",
			"sign":       sign,
			"timestamp":  fmt.Sprintf("%d", info.Data.Timestamp),
		}).
		Get("/api/download"))
	if err != nil {
		return nil, fmt.Errorf("failed to get download link: %w", err)
	}

	var dInfo downloadInfo
	if err := json.Unmarshal(body, &dInfo); err != nil {
		return nil, fmt.Errorf("failed to parse download link response: %w", err)
	}
	if dInfo.Errno != 0 {
		return nil, fmt.Errorf("failed to get download link (errno: %d)", dInfo.Errno)
	}
	if len(dInfo.Dlink) == 0 {
		return nil, fmt.Errorf("no download link found in response")
	}

	return &DownloadLink{
		Dlink:    dInfo.Dlink[0].Dlink,
		FileSize: dInfo.FileInfo.Size,
		FileName: path.Base(dInfo.FileInfo.Filename),
	}, nil
}

type DownloadFile struct {
	RemotePath string
	LocalDir   string
	FileId     uint64 // optional: avoids an extra listing to resolve the fs_id
	Size       int64  // optional (needs FileId): remote size as listed, used to skip finished files
}

// Download downloads files one after another. Each file is split into chunks
// that are fetched concurrently, retried on errors and, if interrupted,
// resumed on the next run from a state file kept next to the partial file.
//
// A file that fails does not stop the others; all failures are reported at the end.
func (c *Client) Download(ctx context.Context, downloadFiles []DownloadFile, receiver <-chan DownloadFile, opts *DownloadOptions) error {
	if downloadFiles == nil && receiver == nil {
		return fmt.Errorf("must specify one of downloadFiles or receiver")
	}
	o := opts.withDefaults()

	defer log.SetOutput(os.Stderr)
	log.SetOutput(io.Discard)

	p := mpb.NewWithContext(ctx,
		mpb.WithOutput(os.Stderr),
		mpb.WithWidth(25),
		mpb.WithRefreshRate(180*time.Millisecond),
	)

	recvChan := receiver
	if recvChan == nil {
		listChan := make(chan DownloadFile, len(downloadFiles))
		for _, downloadFile := range downloadFiles {
			listChan <- downloadFile
		}
		close(listChan)
		recvChan = listChan
	}

	// Disable keep-alives to prevent "Unsolicited response" errors on idle connections
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			DisableKeepAlives: true,
		},
	}

	var errs []error
	fileCnt := 0
	for downloadFile := range recvChan {
		if ctx.Err() != nil {
			break
		}
		fileCnt++
		if err := c.downloadOne(ctx, p, httpClient, downloadFile, &o, fileCnt); err != nil {
			if ctx.Err() != nil {
				break
			}
			err = fmt.Errorf("%s: %w", downloadFile.RemotePath, err)
			fmt.Fprintf(p, "✗ %v\n", err)
			errs = append(errs, err)
		}
	}

	p.Wait()

	if ctx.Err() != nil {
		return fmt.Errorf("download interrupted; run the same command again to resume")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d file(s) failed:\n%w", len(errs), fileCnt, errors.Join(errs...))
	}
	return nil
}

// isComplete reports whether outputPath already holds a finished download of the given size.
func isComplete(outputPath string, size int64) bool {
	fi, err := os.Stat(outputPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false
	}
	_, err = os.Stat(outputPath + stateSuffix)
	return errors.Is(err, os.ErrNotExist)
}

func (c *Client) downloadOne(
	ctx context.Context,
	p *mpb.Progress,
	httpClient *http.Client,
	df DownloadFile,
	opts *DownloadOptions,
	fileCnt int,
) error {
	dirInfo, err := os.Stat(df.LocalDir)
	if err != nil {
		return err
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%s: output path is not a directory", df.LocalDir)
	}

	fileName := path.Base(df.RemotePath)
	outputPath := filepath.Join(df.LocalDir, fileName)

	// Cheap check first, without any API call.
	if !opts.NoResume && df.FileId != 0 && isComplete(outputPath, df.Size) {
		fmt.Fprintf(p, "✓ %s: already downloaded, skipping\n", outputPath)
		return nil
	}

	fileId := df.FileId
	if fileId == 0 {
		if fileId, err = c.lookupFileId(df.RemotePath); err != nil {
			return err
		}
	}
	dLink, err := c.getDownloadLinkById(fileId)
	if err != nil {
		return err
	}
	fileSize := int64(dLink.FileSize)

	if !opts.NoResume && df.FileId == 0 && isComplete(outputPath, fileSize) {
		fmt.Fprintf(p, "✓ %s: already downloaded, skipping\n", outputPath)
		return nil
	}

	partPath := outputPath + partSuffix
	statePath := outputPath + stateSuffix

	// Resume from a previous attempt when its state matches this remote file.
	var state *downloadState
	if !opts.NoResume {
		state = loadDownloadState(statePath, fileId, fileSize)
		if state != nil {
			if fi, err := os.Stat(partPath); err != nil || fi.Size() != fileSize {
				state = nil
			}
		}
	}
	flags := os.O_RDWR | os.O_CREATE
	if state == nil {
		state = newDownloadState(df.RemotePath, fileId, fileSize, opts.DownloadChunkSize, opts.MaxConcurrency)
		flags |= os.O_TRUNC
	} else if done := state.doneBytes(); done > 0 {
		fmt.Fprintf(p, "↻ %s: resuming at %.1f%%\n", fileName, float64(done)*100/float64(max(fileSize, 1)))
	}

	file, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Truncate(fileSize); err != nil {
		return err
	}
	if err := state.save(statePath); err != nil {
		return err
	}

	// Progress counters, one per chunk; the state is updated from them.
	done := make([]atomic.Int64, len(state.Chunks))
	for i, ch := range state.Chunks {
		done[i].Store(ch.Done)
	}
	persist := func() error {
		// Snapshot the counters before syncing: every byte counted here has
		// already been handed to the OS, so after Sync it is on disk.
		for i := range state.Chunks {
			state.Chunks[i].Done = done[i].Load()
		}
		if err := file.Sync(); err != nil {
			return err
		}
		return state.save(statePath)
	}

	resumed := state.doneBytes()
	totalBar := p.MustAdd(fileSize,
		mpb.BarStyle().Lbound("[").Filler("=").Tip(">").Padding("-").Rbound("]").Build(),
		mpb.BarPriority(fileCnt*1000),
		mpb.PrependDecorators(
			decor.OnCompleteOrOnAbort(decor.Spinner(nil, decor.WCSyncSpaceR), "✓"),
			decor.Name(fmt.Sprintf("%s ", fileName), decor.WCSyncSpaceR),
			decor.NewPercentage("%.1f", decor.WCSyncSpace),
			decor.Name(" ", decor.WCSyncWidthR),
		),
		mpb.AppendDecorators(
			decor.CountersKibiByte("%.2f / %.2f ", decor.WCSyncSpace),
			sessionSpeed(resumed, "% .2f", decor.WCSyncSpace),
			decor.OnComplete(decor.Name("ETA", decor.WCSyncSpace), ""),
			decor.OnComplete(sessionETA(resumed, decor.WCSyncSpace), ""),
		),
	)
	totalBar.SetCurrent(resumed)
	defer totalBar.Abort(false) // no-op once complete

	links := &linkHolder{
		url: dLink.Dlink,
		fetch: func() (string, error) {
			l, err := c.getDownloadLinkById(fileId)
			if err != nil {
				return "", err
			}
			return l.Dlink, nil
		},
	}

	// Save progress periodically while the chunks are running.
	stopSaver := make(chan struct{})
	saverDone := make(chan struct{})
	go func() {
		defer close(saverDone)
		ticker := time.NewTicker(stateSaveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopSaver:
				return
			case <-ticker.C:
				persist()
			}
		}
	}()

	multiChunk := len(state.Chunks) > 1
	sem := make(chan struct{}, opts.MaxConcurrency)
	g, gctx := errgroup.WithContext(ctx)
	for i, ch := range state.Chunks {
		if ch.Done >= ch.length() {
			continue
		}
		i, ch := i, ch

		select {
		case sem <- struct{}{}:
		case <-gctx.Done():
		}
		if gctx.Err() != nil {
			break
		}

		g.Go(func() error {
			defer func() { <-sem }()

			var chunkBar *mpb.Bar
			if multiChunk {
				chunkResumed := done[i].Load()
				chunkBar = p.MustAdd(ch.length(),
					mpb.BarStyle().Lbound("[").Filler("=").Tip(">").Padding("-").Rbound("]").Build(),
					mpb.BarPriority(fileCnt*1000+i+1),
					mpb.BarRemoveOnComplete(),
					mpb.PrependDecorators(
						decor.Name("\033[2m"),
						decor.Name("", decor.WCSyncSpaceR),
						decor.Name(fmt.Sprintf("  Chunk #%d", i+1), decor.WCSyncSpaceR),
						decor.NewPercentage("%.0f", decor.WCSyncSpace),
						decor.Name(" ", decor.WCSyncWidthR),
					),
					mpb.AppendDecorators(
						decor.CountersKibiByte("%.2f / %.2f ", decor.WCSyncSpace),
						sessionSpeed(chunkResumed, "% .1f", decor.WCSyncSpace),
						decor.Name("\033[0m"),
					),
				)
				chunkBar.SetCurrent(chunkResumed)
				defer chunkBar.Abort(true)
			}

			return c.fetchChunk(gctx, httpClient, links, file, chunkJob{
				index: i,
				start: ch.Start,
				end:   ch.End,
				done:  &done[i],
				onWrite: func(n int) {
					totalBar.IncrBy(n)
					if chunkBar != nil {
						chunkBar.IncrBy(n)
					}
				},
			}, opts)
		})
	}

	dlErr := g.Wait()
	close(stopSaver)
	<-saverDone
	saveErr := persist()

	if dlErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return dlErr
	}
	if saveErr != nil {
		return saveErr
	}
	if got := state.doneBytes(); got != fileSize {
		return fmt.Errorf("incomplete download: got %d of %d bytes", got, fileSize)
	}

	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(partPath, outputPath); err != nil {
		return err
	}
	os.Remove(statePath)
	if fileSize == 0 {
		totalBar.SetTotal(-1, true)
	}
	return nil
}

// sessionSpeed shows the average speed of this run, ignoring bytes that were
// already present from an earlier, resumed attempt.
func sessionSpeed(resumed int64, format string, wcc ...decor.WC) decor.Decorator {
	start := time.Now()
	return decor.Any(func(s decor.Statistics) string {
		elapsed := time.Since(start).Seconds()
		if elapsed <= 0 {
			return ""
		}
		speed := float64(s.Current-resumed) / elapsed
		return fmt.Sprintf(format, decor.SizeB1024(int64(speed))) + "/s "
	}, wcc...)
}

// sessionETA estimates the remaining time from the speed of this run.
func sessionETA(resumed int64, wcc ...decor.WC) decor.Decorator {
	start := time.Now()
	return decor.Any(func(s decor.Statistics) string {
		got := s.Current - resumed
		if got <= 0 {
			return "--"
		}
		elapsed := time.Since(start)
		remaining := time.Duration(float64(elapsed) * float64(s.Total-s.Current) / float64(got))
		return remaining.Round(time.Second).String()
	}, wcc...)
}
