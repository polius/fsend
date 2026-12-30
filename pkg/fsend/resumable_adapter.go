package fsend

import (
	"errors"

	"github.com/polius/fsend/internal/transfer"
)

type partialFileAdapter struct{ PartialFile }

type partialWriterAdapter struct{ PartialWriter }

type resumableAdapter struct{ s ResumableSink }

func (a resumableAdapter) OpenDir(path string) error { return a.s.OpenDir(path) }

func (a resumableAdapter) OpenPartial(path string, size uint64, modTime int64) (transfer.PartialFile, bool, error) {
	f, ok, err := a.s.OpenPartial(path, size, modTime)
	if err != nil || !ok {
		return nil, ok, err
	}
	return partialFileAdapter{f}, true, nil
}

func (a resumableAdapter) OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (transfer.PartialWriter, error) {
	w, err := a.s.OpenPartialWriter(path, size, modTime, offset, resume)
	if err != nil {
		return nil, err
	}
	return partialWriterAdapter{w}, nil
}

func (a resumableAdapter) CommitPartial(path string, size uint64, modTime int64) error {
	return a.s.CommitPartial(path, size, modTime)
}

func (a resumableAdapter) DiscardPartial(path string, size uint64, modTime int64) error {
	return a.s.DiscardPartial(path, size, modTime)
}

func (a resumableAdapter) IsComplete(path string, size uint64, modTime int64) (bool, error) {
	return a.s.IsComplete(path, size, modTime)
}

func (a resumableAdapter) Finish() error { return a.s.Finish() }

func (a resumableAdapter) Abort(err error) error { return a.s.Abort(err) }

// fileSinkResumable adapts a non-resumable FileSink to the ResumableSink
// interface so ModeFiles transfers use the core per-file receiver instead of
// tar-streaming through a second implementation in this package. Existing
// partials are never reused; each transfer starts fresh.
type fileSinkResumable struct{ FileSink }

type fileWriterPartial struct{ FileWriter }

func (w fileWriterPartial) Write(p []byte) error { return w.FileWriter.Write(p) }
func (w fileWriterPartial) Truncate(uint64) error {
	return errors.New("fsend: truncate is not supported by a non-resumable FileSink")
}
func (w fileWriterPartial) Close() error { return w.FileWriter.Close() }
func (w fileWriterPartial) Abort() error { return w.FileWriter.Abort() }

func (s fileSinkResumable) OpenPartial(string, uint64, int64) (PartialFile, bool, error) {
	return nil, false, nil
}

func (s fileSinkResumable) OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (PartialWriter, error) {
	if resume || offset != 0 {
		return nil, errors.New("fsend: resume is not supported by a non-resumable FileSink")
	}
	w, err := s.OpenFile(path, size, modTime)
	if err != nil {
		return nil, err
	}
	return fileWriterPartial{w}, nil
}

func (s fileSinkResumable) CommitPartial(string, uint64, int64) error  { return nil }
func (s fileSinkResumable) DiscardPartial(string, uint64, int64) error { return nil }
func (s fileSinkResumable) IsComplete(string, uint64, int64) (bool, error) {
	return false, nil
}
