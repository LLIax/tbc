package terabox

import (
	"context"
	"crypto/rc4"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path"
	"tbc/internal/util"
	"time"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/sync/errgroup"
)

type DownloadOptions struct {
	DownloadChunkSize int64
	MaxConcurrency    int64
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

type progressWriter struct {
	totalBar *mpb.Bar
	chunkBar *mpb.Bar
	writer   io.Writer
	lastTime time.Time
}

type offsetWriter struct {
	file   *os.File
	offset int64
}

func (w *offsetWriter) Write(p []byte) (n int, err error) {
	n, err = w.file.WriteAt(p, w.offset)
	w.offset += int64(n)
	return
}

func (pw *progressWriter) Write(p []byte) (n int, err error) {
	n, err = pw.writer.Write(p)
	if pw.totalBar != nil {
		if pw.lastTime.Unix() > 0 {
			pw.totalBar.EwmaIncrBy(n, time.Since(pw.lastTime))
		} else {
			pw.totalBar.IncrBy(n)
		}
	}
	if pw.chunkBar != nil {
		if pw.lastTime.Unix() > 0 {
			pw.chunkBar.EwmaIncrBy(n, time.Since(pw.lastTime))
		} else {
			pw.chunkBar.IncrBy(n)
		}
	}
	pw.lastTime = time.Now()
	return
}

type DownloadFile struct {
	RemotePath string
	LocalDir   string
	FileId     uint64 // optional: avoids an extra listing to resolve the fs_id
	Size       int64  // optional: remote size as listed, used to skip finished files
}

func (c *Client) Download(ctx context.Context, downloadFiles []DownloadFile, receiver <-chan DownloadFile, opts *DownloadOptions) error {
	if downloadFiles == nil && receiver == nil {
		return fmt.Errorf("must specify one of downloadFiles or receiver")
	}

	defer log.SetOutput(os.Stderr)
	log.SetOutput(io.Discard)

	p := mpb.NewWithContext(ctx,
		mpb.WithOutput(os.Stderr),
		mpb.WithWidth(25),
		mpb.WithRefreshRate(180*time.Millisecond),
	)

	downloadChunkSize := opts.DownloadChunkSize
	downloadConcurrency := opts.MaxConcurrency

	recvChan := receiver
	if recvChan == nil {
		listChan := make(chan DownloadFile, len(downloadFiles))
		for _, downloadFile := range downloadFiles {
			listChan <- downloadFile
		}
		close(listChan)
		recvChan = listChan
	}

	// Create a custom HTTP client for downloading chunks
	// Disable keep-alives to prevent "Unsolicited response" errors on idle connections
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			DisableKeepAlives: true,
		},
	}

	fileCnt := 0
	for downloadFile := range recvChan {
		remotePath := downloadFile.RemotePath
		outputDir := downloadFile.LocalDir

		var dLink *DownloadLink
		var err error
		if downloadFile.FileId != 0 {
			dLink, err = c.getDownloadLinkById(downloadFile.FileId)
		} else {
			dLink, err = c.GetDownloadLink(remotePath)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", remotePath, err)
		}

		dirInfo, err := os.Stat(outputDir)
		if err != nil {
			return err
		}
		if !dirInfo.IsDir() {
			return fmt.Errorf("Specified output directory is not a directory")
		}
		fileSize := int64(dLink.FileSize)
		fileName := dLink.FileName
		outputPath := path.Join(outputDir, fileName)

		file, err := os.Create(outputPath)
		if err != nil {
			return err
		}
		defer file.Close()

		if fileSize > downloadChunkSize {
			if err := file.Truncate(fileSize); err != nil {
				return err
			}
		}

		fileCnt += 1
		totalBar, _ := p.Add(fileSize,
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
				decor.AverageSpeed(decor.SizeB1024(0), "% .2f ", decor.WCSyncSpace),
				decor.OnComplete(decor.Name("ETA", decor.WCSyncSpace), ""),
				decor.OnComplete(decor.AverageETA(decor.ET_STYLE_GO, decor.WCSyncSpace), ""),
			),
		)

		chunkCount := 0
		var numChunks int64 = 1
		if downloadConcurrency > 1 {
			numChunks = (fileSize + downloadChunkSize - 1) / downloadChunkSize
		}
		chunkSize := int64(math.Ceil(float64(fileSize) / float64(numChunks)))

		sem := make(chan struct{}, downloadConcurrency)
		g, ctx := errgroup.WithContext(ctx)

		for start := int64(0); start < fileSize; start += chunkSize {
			start := start
			end := start + chunkSize - 1
			if end >= fileSize {
				end = fileSize - 1
			}
			chunkNo := chunkCount + 1
			barPriority := fileCnt*1000 + chunkNo

			sem <- struct{}{}
			g.Go(func() error {
				defer func() { <-sem }()

				var chunkBar *mpb.Bar = nil
				if numChunks > 1 {
					chunkBar, _ = p.Add(end-start+1,
						mpb.BarStyle().Lbound("[").Filler("=").Tip(">").Padding("-").Rbound("]").Build(),
						mpb.BarPriority(barPriority),
						mpb.BarRemoveOnComplete(),
						mpb.PrependDecorators(
							decor.Name("\033[2m"),
							decor.Name("", decor.WCSyncSpaceR),
							decor.Name(fmt.Sprintf("  Chunk #%d", chunkNo), decor.WCSyncSpaceR),
							decor.NewPercentage("%.0f", decor.WCSyncSpace),
							decor.Name(" ", decor.WCSyncWidthR),
						),
						mpb.AppendDecorators(
							decor.CountersKibiByte("%.2f / %.2f ", decor.WCSyncSpace),
							decor.AverageSpeed(decor.SizeB1024(0), "% .1f ", decor.WCSyncSpace),
							decor.Name("\033[0m"),
						),
					)
				}

				req, err := http.NewRequest("GET", dLink.Dlink, nil)
				if err != nil {
					return fmt.Errorf("Error creating request: %w", err)
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
				req.Header.Set("User-Agent", userAgent)
				req.Header.Set("Referer", baseUrl)
				req.Close = true // Ensure connection is closed
				for _, cookie := range c.cookies {
					req.AddCookie(cookie)
				}

				resp, err := httpClient.Do(req.WithContext(ctx))
				if err != nil {
					return fmt.Errorf("Failed to send request: %w", err)
				}
				defer resp.Body.Close()

				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
					return fmt.Errorf("Invalid status code: %d", resp.StatusCode)
				}

				pw := &progressWriter{
					writer:   &offsetWriter{file: file, offset: start},
					totalBar: totalBar,
					chunkBar: chunkBar,
				}

				if _, err := io.Copy(pw, resp.Body); err != nil {
					return fmt.Errorf("Failed to write response: %w", err)
				}

				return nil
			})
			chunkCount++
		}

		if err := g.Wait(); err != nil {
			return err
		}
	}

	p.Wait()
	return nil
}
