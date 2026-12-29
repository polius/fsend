package transfer

import (
	"context"
	"fmt"
	"os"

	"github.com/polius/fsend/internal/conv"
)

func (s *Source) open() (SourceReader, error) {
	if s.Open != nil {
		return s.Open()
	}
	if s.AbsPath == "" {
		return nil, fmt.Errorf("source %q has no path or opener", s.Entry.RelativePath)
	}
	return os.Open(s.AbsPath)
}

func (s *Source) isDisk() bool { return s.Open == nil && s.AbsPath != "" }

// hashSourceRoot computes the BLAKE3 tree root of a whole source, using the
// disk cache when possible and the opener for virtual sources.
func hashSourceRoot(ctx context.Context, src *Source, progress func(int64)) ([32]byte, error) {
	if src.isDisk() {
		return hashCache.fileRoot(ctx, src.AbsPath, progress)
	}
	f, err := src.open()
	if err != nil {
		return [32]byte{}, err
	}
	defer func() { _ = f.Close() }()
	blocks, err := hashBlocksFrom(ctx, f, 0, conv.Int64(src.Entry.Size), progress)
	if err != nil {
		return [32]byte{}, err
	}
	return foldRoot(blocks, src.Entry.Size), nil
}

// hashSourcePrefix hashes the first n bytes of a source for resume checks.
// Virtual sources are not cached; the disk path keeps the existing cache.
func hashSourcePrefix(ctx context.Context, src *Source, n int64, progress func(int64)) ([][32]byte, fileID, error) {
	if src.isDisk() {
		return hashCache.hashPrefix(ctx, src.AbsPath, n, progress)
	}
	f, err := src.open()
	if err != nil {
		return nil, fileID{}, err
	}
	defer func() { _ = f.Close() }()
	blocks, err := hashBlocksFrom(ctx, f, 0, n, progress)
	return blocks, fileID{}, err
}
