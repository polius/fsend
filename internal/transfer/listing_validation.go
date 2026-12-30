package transfer

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// sanitizedListingEntry is one validated sender listing entry. rel is the
// OS-native sanitized path (empty when unplaceableReason is set); slash is
// the cleaned portable path used for deduplication and display.
type sanitizedListingEntry struct {
	entry             wire.ListingEntry
	rel               string
	slash             string
	unplaceableReason string
}

// sanitizeListingEntries validates entry types, sanitizes paths and rejects
// duplicates. With allowUnplaceable, names this OS cannot create are kept
// with an unplaceableReason for the caller to refuse or display; otherwise
// they are rejected like any other unsafe path.
func sanitizeListingEntries(entries []wire.ListingEntry, allowSymlinks, allowUnplaceable bool) ([]sanitizedListingEntry, error) {
	out := make([]sanitizedListingEntry, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.Type.Valid() || (e.Type == wire.EntrySymlink && !allowSymlinks) {
			return nil, fmt.Errorf("%w: peer sent an entry of type %d (%q); fsend accepts only files, folders and negotiated links",
				fserrors.ErrPathTraversal, e.Type, e.RelativePath)
		}
		v := sanitizedListingEntry{entry: e}
		rel, err := SanitizeRelativePath(e.RelativePath)
		if err != nil {
			var un *UnplaceableError
			if !allowUnplaceable || !errors.As(err, &un) {
				return nil, fmt.Errorf("%w: %v", fserrors.ErrPathTraversal, err)
			}
			v.slash = path.Clean(e.RelativePath)
			v.unplaceableReason = un.Reason
		} else {
			v.rel = rel
			v.slash = filepath.ToSlash(rel)
		}
		if _, dup := seen[v.slash]; dup {
			return nil, fmt.Errorf("%w: duplicate path %q", fserrors.ErrProtocolError, e.RelativePath)
		}
		seen[v.slash] = struct{}{}
		out = append(out, v)
	}
	return out, nil
}
