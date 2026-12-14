package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/polius/fsend/internal/uxlog"

	"github.com/polius/fsend/internal/conv"
)

// previewRows is how many files the pre-transfer preview lists before
// collapsing the rest into a "… and N more" line. The rows shown are the
// largest, so they're the ones that dominate the transfer.
const previewRows = 10

// previewItem is one row of the pre-transfer file list.
//
//   - note is a status annotation ("up to date", "differs", "resume"); ""
//     omits it. "differs" is the one that warrants attention, so it's the
//     only one rendered in colour rather than dimmed.
//   - from is a *followed* symlink's origin (a sender-side annotation); the row
//     has a real size and renders "name (→ target)".
type previewItem struct {
	name string
	size uint64
	note string
	from string
}

// renderPreview writes a size-sorted, truncated file list to w, as list
// rows under the artifact summary line. Names must already be sanitized for
// display. Single-item lists print nothing — the summary line already names
// the file. The wrapping directory shared by every row is stripped (it's in
// the headline), and sizes are right-aligned so the list reads as a manifest.
func renderPreview(w io.Writer, items []previewItem) {
	if len(items) <= 1 {
		return
	}
	stripCommonDir(items)
	// Largest first; ties broken by name so the output is deterministic.
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].size != items[j].size {
			return items[i].size > items[j].size
		}
		return items[i].name < items[j].name
	})

	out := uxlog.On(w)
	// "… and 1 more" costs the row it hides: uxlog.Shown prints it instead.
	shown := uxlog.Shown(len(items), previewRows)
	// Name first (the row's subject, default text), then the size and any
	// note as faint detail — except "differs", the one note that needs a
	// decision. Names pad to one column, capped so a single long path
	// doesn't push every size off screen; the padding counts display
	// columns, so names in a wide script still line the sizes up.
	nameWidth, sizeWidth, noteWidth := 0, 0, 0
	for _, it := range items[:shown] {
		nameWidth = max(nameWidth, min(nameColumnCap, uxlog.Width(rowName(it))))
		sizeWidth = max(sizeWidth, len(sizeCell(it)))
		if it.note != "" {
			noteWidth = max(noteWidth, len(uxlog.Gap)+uxlog.Width(it.note))
		}
	}
	// On a terminal the row also fits its width: the name column gives way
	// and long notes are clipped so the row never runs past the pane.
	cols := 0
	if w == os.Stderr {
		cols = uxlog.Columns()
	}
	avail := 0
	if cols > 0 {
		avail = cols - 1 - len(uxlog.ItemRow(""))
		gapW := len(uxlog.Gap)
		if avail >= 1+gapW+sizeWidth {
			budget := avail - gapW - sizeWidth
			if noteWidth > 0 {
				if budget-gapW-noteWidth < min(nameWidth, 12) {
					// Long notes share the row with the name rather than
					// pushing it off the pane.
					content := max(2, budget-gapW)
					nameWidth = min(nameWidth, max(1, content*2/3))
				} else {
					nameWidth = min(nameWidth, budget-gapW-noteWidth)
				}
			} else {
				nameWidth = min(nameWidth, budget)
			}
		}
	}
	for _, it := range items[:shown] {
		name := rowName(it)
		size := sizeCell(it)
		plain := func() string {
			row := name + uxlog.Gap + size
			if it.note != "" {
				row += uxlog.Gap + it.note
			}
			return row
		}
		if cols > 0 && (avail < 1+len(uxlog.Gap)+sizeWidth || nameWidth < 1) {
			// Extremely cramped pane: keep the information as one clipped row.
			out.Item(uxlog.Clip(plain(), max(1, avail)))
			continue
		}
		if cols > 0 && uxlog.Width(name) > nameWidth {
			name = uxlog.Clip(name, nameWidth)
		}
		line := uxlog.Path(uxlog.PadRight(name, nameWidth)) + uxlog.Gap + uxlog.Muted(fmt.Sprintf("%*s", sizeWidth, size))
		if it.note != "" {
			note := it.note
			if cols > 0 {
				budget := avail - nameWidth - len(uxlog.Gap) - sizeWidth - len(uxlog.Gap)
				if budget < 1 {
					continue
				}
				if uxlog.Width(note) > budget {
					note = uxlog.Clip(note, budget)
				}
			}
			line += uxlog.Gap + noteText(note)
		}
		out.Item(line)
	}
	if more := len(items) - shown; more > 0 {
		var rest uint64
		for _, it := range items[shown:] {
			rest += it.size
		}
		moreLine := fmt.Sprintf("… and %d more (%s)", more, uxlog.HumanBytes(conv.Int64(rest)))
		if cols > 0 {
			moreLine = uxlog.Clip(moreLine, max(1, avail))
		}
		out.Item(uxlog.Muted(moreLine))
	}
}

// nameColumnCap bounds the padded name column of a file list.
const nameColumnCap = 40

// rowName is a row's name cell, with a followed symlink's origin (path
// material too): "name (→ target)".
func rowName(it previewItem) string {
	if it.from != "" {
		return it.name + " (→ " + it.from + ")"
	}
	return it.name
}

// sizeCell renders the size column for one row.
func sizeCell(it previewItem) string {
	return uxlog.HumanBytes(conv.Int64(it.size))
}

// noteText colours a status tag: "differs" needs a decision, so it wears
// the warning colour; the rest ("up to date", "resume") are faint — rows
// that need no attention recede.
func noteText(note string) string {
	if note == "differs" {
		return uxlog.Alert(note)
	}
	return uxlog.Muted(note)
}

// stripCommonDir removes the longest leading directory prefix shared by every
// row (e.g. the wrapping "proj/" already shown in the headline), leaving the
// part that distinguishes each row, and returns that prefix ("" when nothing
// was stripped). A no-op when the rows don't share a root (multi-path or
// contents sends). Only whole path segments are stripped, and never a
// basename.
func stripCommonDir(items []previewItem) string {
	if len(items) < 2 {
		return ""
	}
	segs := strings.Split(items[0].name, "/")
	if len(segs) < 2 {
		return "" // first row has no directory component
	}
	prefix := segs[:len(segs)-1] // candidate: item0's directories
	for _, it := range items[1:] {
		s := strings.Split(it.name, "/")
		n := 0
		for n < len(prefix) && n < len(s)-1 && prefix[n] == s[n] {
			n++
		}
		prefix = prefix[:n]
		if len(prefix) == 0 {
			return ""
		}
	}
	stripped := strings.Join(prefix, "/") + "/"
	cut := len(stripped) // include the trailing slash
	for i := range items {
		if len(items[i].name) > cut {
			items[i].name = items[i].name[cut:]
		}
	}
	return stripped
}
