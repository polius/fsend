package fsend

import "github.com/polius/fsend/internal/transfer"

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
