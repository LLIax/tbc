package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"tbc/internal/terabox"

	"golang.org/x/sync/errgroup"
)

// Download downloads remote files and directories (recursively) into destDir.
func Download(
	ctx context.Context,
	client *terabox.Client,
	remotePaths []string,
	destDir string,
	opts *terabox.DownloadOptions,
) error {
	if err := os.MkdirAll(destDir, os.ModePerm); err != nil {
		return fmt.Errorf("cannot create destination directory: %w", err)
	}

	// Cancelled when the downloader returns, so the lister can never block
	// forever on a channel nobody reads any more.
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	listChan := make(chan terabox.DownloadFile, opts.MaxConcurrency)

	eg, egctx := errgroup.WithContext(listCtx)
	eg.Go(func() error {
		defer close(listChan)
		return listRecursive(egctx, client, remotePaths, destDir, listChan)
	})

	dlErr := client.Download(ctx, nil, listChan, opts)
	cancel()
	listErr := eg.Wait()

	return errors.Join(listErr, dlErr)
}

func listRecursive(
	ctx context.Context,
	client *terabox.Client,
	remotePaths []string,
	destDir string,
	sender chan<- terabox.DownloadFile,
) error {
	files, dirs := List(ctx, client, remotePaths, terabox.OrderByName, false)

	if len(files.GetItems()) == 0 && len(dirs) == 0 {
		return fmt.Errorf("No valid file or directory specified")
	}

	send := func(item *terabox.Item, localDir string) bool {
		select {
		case <-ctx.Done():
			return false
		case sender <- terabox.DownloadFile{
			RemotePath: item.Path,
			LocalDir:   localDir,
			FileId:     item.FileId,
			Size:       int64(item.Size),
		}:
			return true
		}
	}

	for _, file := range files.GetItems() {
		if file.IsDir != 0 {
			// matched by a wildcard: download the whole directory
			if err := listRecursive(ctx, client, []string{file.Path}, destDir, sender); err != nil {
				return err
			}
			continue
		}
		if !send(file, destDir) {
			return nil
		}
	}

	for _, dir := range dirs {
		baseDir := path.Join(destDir, path.Base(path.Clean(dir.Path)))
		if stat, err := os.Stat(baseDir); err != nil {
			if err := os.MkdirAll(baseDir, os.ModePerm); err != nil {
				return fmt.Errorf("Failed to create directory %q: %w", baseDir, err)
			}
		} else if !stat.IsDir() {
			return fmt.Errorf("%q exists and is not a directory", baseDir)
		}

		var innerDirs []string
		for _, item := range dir.GetItems() {
			if item.IsDir == 0 {
				if !send(item, baseDir) {
					return nil
				}
			} else {
				innerDirs = append(innerDirs, item.Path)
			}
		}

		if len(innerDirs) > 0 {
			if err := listRecursive(ctx, client, innerDirs, baseDir, sender); err != nil {
				return err
			}
		}
	}
	return nil
}
