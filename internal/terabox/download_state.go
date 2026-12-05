package terabox

import (
	"encoding/json"
	"fmt"
	"os"
)

const (
	partSuffix   = ".tbc-part"
	stateSuffix  = ".tbc-state"
	stateVersion = 1
)

// chunkState is one byte range [Start, End] of a file; Done bytes from Start
// are known to be written to disk.
type chunkState struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	Done  int64 `json:"done"`
}

func (c chunkState) length() int64 { return c.End - c.Start + 1 }

// downloadState is persisted next to a partial download so that an
// interrupted transfer can continue where it stopped.
type downloadState struct {
	Version    int          `json:"version"`
	RemotePath string       `json:"remote_path"`
	FileId     uint64       `json:"fs_id"`
	Size       int64        `json:"size"`
	Chunks     []chunkState `json:"chunks"`
}

func (s *downloadState) doneBytes() int64 {
	var total int64
	for _, ch := range s.Chunks {
		total += ch.Done
	}
	return total
}

// planChunks splits a file of the given size into byte ranges.
// With concurrency 1 the whole file is a single range.
func planChunks(size, chunkSize, concurrency int64) []chunkState {
	if size <= 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = size
	}
	numChunks := int64(1)
	if concurrency > 1 {
		numChunks = (size + chunkSize - 1) / chunkSize
	}
	// spread the size evenly over the chunks
	per := (size + numChunks - 1) / numChunks

	chunks := make([]chunkState, 0, numChunks)
	for start := int64(0); start < size; start += per {
		end := min(start+per-1, size-1)
		chunks = append(chunks, chunkState{Start: start, End: end})
	}
	return chunks
}

func newDownloadState(remotePath string, fileId uint64, size, chunkSize, concurrency int64) *downloadState {
	return &downloadState{
		Version:    stateVersion,
		RemotePath: remotePath,
		FileId:     fileId,
		Size:       size,
		Chunks:     planChunks(size, chunkSize, concurrency),
	}
}

// valid reports whether the state is consistent and describes the given remote file.
func (s *downloadState) valid(fileId uint64, size int64) bool {
	if s.Version != stateVersion || s.FileId != fileId || s.Size != size {
		return false
	}
	next := int64(0)
	for _, ch := range s.Chunks {
		if ch.Start != next || ch.End < ch.Start || ch.Done < 0 || ch.Done > ch.length() {
			return false
		}
		next = ch.End + 1
	}
	return next == size
}

// loadDownloadState returns the saved state if it exists and matches the
// remote file, or nil otherwise.
func loadDownloadState(statePath string, fileId uint64, size int64) *downloadState {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil
	}
	var s downloadState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil
	}
	if !s.valid(fileId, size) {
		return nil
	}
	return &s
}

// save writes the state atomically (write to a temporary file, then rename).
func (s *downloadState) save(statePath string) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("failed to write download state: %w", err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("failed to write download state: %w", err)
	}
	return nil
}
