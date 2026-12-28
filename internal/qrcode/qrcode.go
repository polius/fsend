// Package qrcode implements zero-dependency ISO/IEC 18004 ECC Level M QR code
// encoding, Unicode half-block terminal rendering, and fsend share URI parsing.
package qrcode

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	codepkg "github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
)

type qrVersionSpec struct {
	version    int
	totalBytes int
	shortBS    int
	shortDW    int
	shortCount int
	align      []int
}

// ISO/IEC 18004 ECC Level M parameters for Versions 1 through 9 (up to 180 UTF-8 bytes).
var qrLevelMSpecs = [...]qrVersionSpec{
	{version: 1, totalBytes: 26, shortBS: 26, shortDW: 16, shortCount: 1},
	{version: 2, totalBytes: 44, shortBS: 44, shortDW: 28, shortCount: 1, align: []int{6, 18}},
	{version: 3, totalBytes: 70, shortBS: 70, shortDW: 44, shortCount: 1, align: []int{6, 22}},
	{version: 4, totalBytes: 100, shortBS: 50, shortDW: 32, shortCount: 2, align: []int{6, 26}},
	{version: 5, totalBytes: 134, shortBS: 67, shortDW: 43, shortCount: 2, align: []int{6, 30}},
	{version: 6, totalBytes: 172, shortBS: 43, shortDW: 27, shortCount: 4, align: []int{6, 34}},
	{version: 7, totalBytes: 196, shortBS: 49, shortDW: 31, shortCount: 4, align: []int{6, 22, 38}},
	{version: 8, totalBytes: 242, shortBS: 60, shortDW: 38, shortCount: 2, align: []int{6, 24, 42}},
	{version: 9, totalBytes: 292, shortBS: 58, shortDW: 36, shortCount: 3, align: []int{6, 26, 46}},
}

var (
	gfExp  [512]byte
	gfLog  [256]int
	gfOnce bool
)

func initGF256() {
	if gfOnce {
		return
	}
	x := 1
	for i := range 255 {
		gfExp[i] = byte(x) //nolint:gosec // G115: GF(256) elements fit in 8 bits after 0x11d reduction
		gfLog[x] = i
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
	gfOnce = true
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[gfLog[a]+gfLog[b]]
}

func rsGeneratorPoly(degree int) []byte {
	initGF256()
	gen := []byte{1}
	for i := range degree {
		next := make([]byte, len(gen)+1)
		root := gfExp[i]
		for j, coeff := range gen {
			next[j] ^= coeff
			next[j+1] ^= gfMul(coeff, root)
		}
		gen = next
	}
	return gen[1:]
}

func rsComputeRemainder(data []byte, degree int) []byte {
	gen := rsGeneratorPoly(degree)
	rem := make([]byte, degree)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[degree-1] = 0
		if factor != 0 {
			for j := range degree {
				rem[j] ^= gfMul(gen[j], factor)
			}
		}
	}
	return rem
}

// FormatQRPayload formats a share code and server routing hint into an fsend:// URI.
func FormatQRPayload(code, server string, localOnly bool) string {
	vals := url.Values{}
	vals.Set("code", strings.ToLower(strings.TrimSpace(code)))
	if localOnly {
		vals.Set("local", "1")
	} else {
		srv := strings.TrimSpace(server)
		if srv != "" && !strings.EqualFold(srv, config.DefaultServer) {
			vals.Set("server", srv)
		}
	}
	return "fsend://recv?" + vals.Encode()
}

// ParseQRPayload extracts a validated share code and optional routing hints
// from a scanned fsend:// URI, https:// web share link, CLI command line, or bare share code.
func ParseQRPayload(raw string) (code, server string, localOnly bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false, errors.New("empty QR payload")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "fsend://") {
		u, uerr := url.Parse(s)
		if uerr != nil {
			return "", "", false, fmt.Errorf("invalid fsend URI: %w", uerr)
		}
		q := u.Query()
		c := strings.ToLower(strings.TrimSpace(q.Get("code")))
		if c == "" {
			c = strings.ToLower(strings.Trim(u.Path, "/"))
		}
		if verr := codepkg.Validate(c); verr != nil {
			return "", "", false, fmt.Errorf("invalid share code in URI: %w", verr)
		}
		loc := q.Get("local") == "1" || strings.EqualFold(q.Get("local"), "true")
		srv := strings.TrimSpace(q.Get("server"))
		return c, srv, loc, nil
	}
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		u, uerr := url.Parse(s)
		if uerr != nil || u.Host == "" {
			return "", "", false, fmt.Errorf("invalid share URL: %w", uerr)
		}
		var candidates []string
		frag := strings.TrimSpace(u.Fragment)
		if frag != "" {
			if fq, ferr := url.ParseQuery(frag); ferr == nil && fq.Get("code") != "" {
				candidates = append(candidates, fq.Get("code"))
			}
			candidates = append(candidates, strings.TrimPrefix(frag, "/"))
		}
		q := u.Query()
		if q.Get("code") != "" {
			candidates = append(candidates, q.Get("code"))
		}
		if p := strings.Trim(u.Path, "/"); p != "" {
			candidates = append(candidates, p)
		}
		for _, cand := range candidates {
			norm := strings.ToLower(strings.TrimSpace(cand))
			if codepkg.Validate(norm) == nil {
				srv := strings.TrimSpace(q.Get("server"))
				if srv == "" {
					if strings.EqualFold(u.Scheme, "http") {
						srv = "http://" + u.Host
					} else {
						srv = u.Host
					}
				}
				return norm, srv, false, nil
			}
		}
		return "", "", false, errors.New("no valid fsend share code found in URL")
	}
	fields := strings.Fields(s)
	for i := range fields {
		tok := strings.ToLower(strings.TrimSpace(fields[i]))
		if tok == "--local" {
			localOnly = true
			continue
		}
		if tok == "--server" && i+1 < len(fields) {
			server = strings.TrimSpace(fields[i+1])
			continue
		}
		if after, ok := strings.CutPrefix(fields[i], "--server="); ok {
			server = strings.TrimSpace(after)
			continue
		}
		if codepkg.Validate(tok) == nil {
			code = tok
		}
	}
	if code == "" {
		return "", "", false, errors.New("no valid fsend share code found")
	}
	return code, server, localOnly, nil
}

// EncodeQRMatrix encodes text as an ISO/IEC 18004 ECC-Level-M QR matrix (true = dark).
func EncodeQRMatrix(text string) ([][]bool, error) {
	raw := []byte(text)
	if len(raw) == 0 {
		return nil, errors.New("QR payload cannot be empty")
	}
	var spec *qrVersionSpec
	for i := range qrLevelMSpecs {
		capBytes := qrTotalDataBytes(&qrLevelMSpecs[i]) - 2
		if len(raw) <= capBytes {
			spec = &qrLevelMSpecs[i]
			break
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("QR payload too long (%d bytes; max 180)", len(raw))
	}

	dataCW := buildQRDataCodewords(raw, qrTotalDataBytes(spec))
	fullStream := interleaveQRBlocks(dataCW, spec)

	size := spec.version*4 + 17
	baseGrid := make([][]bool, size)
	reserved := make([][]bool, size)
	for y := range size {
		baseGrid[y] = make([]bool, size)
		reserved[y] = make([]bool, size)
	}
	drawFunctionPatterns(baseGrid, reserved, spec)
	placeDataBits(baseGrid, reserved, fullStream)

	bestScore := int(^uint(0) >> 1)
	var bestGrid [][]bool
	for mask := range 8 {
		candidate := cloneQRGrid(baseGrid)
		applyQRMask(candidate, reserved, mask)
		drawFormatBits(candidate, mask)
		score := qrPenaltyScore(candidate)
		if score < bestScore {
			bestScore = score
			bestGrid = candidate
		}
	}
	return bestGrid, nil
}

func qrTotalDataBytes(spec *qrVersionSpec) int {
	longCount := (spec.totalBytes - spec.shortBS*spec.shortCount) / (spec.shortBS + 1)
	return spec.shortDW*spec.shortCount + (spec.shortDW+1)*longCount
}

func buildQRDataCodewords(payload []byte, capacity int) []byte {
	totalBits := capacity * 8
	bits := make([]byte, 0, totalBits)
	appendBits := func(val, count int) {
		for i := count - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>i)&1)) //nolint:gosec // G115: masked to 1 bit
		}
	}
	appendBits(0x4, 4)
	appendBits(len(payload), 8)
	for _, b := range payload {
		appendBits(int(b), 8)
	}
	for range 4 {
		if len(bits) >= totalBits {
			break
		}
		bits = append(bits, 0)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	out := make([]byte, 0, capacity)
	for i := 0; i < len(bits); i += 8 {
		var cw byte
		for j := range 8 {
			cw = (cw << 1) | bits[i+j]
		}
		out = append(out, cw)
	}
	padBytes := [2]byte{0xEC, 0x11}
	for idx := 0; len(out) < capacity; idx++ {
		out = append(out, padBytes[idx&1])
	}
	return out
}

func interleaveQRBlocks(data []byte, spec *qrVersionSpec) []byte {
	longCount := (spec.totalBytes - spec.shortBS*spec.shortCount) / (spec.shortBS + 1)
	blockCount := spec.shortCount + longCount
	ecLen := spec.shortBS - spec.shortDW

	dataBlocks := make([][]byte, blockCount)
	ecBlocks := make([][]byte, blockCount)
	offset := 0
	maxDataLen := spec.shortDW
	if longCount > 0 {
		maxDataLen++
	}
	for i := range blockCount {
		dLen := spec.shortDW
		if i >= spec.shortCount {
			dLen++
		}
		blk := data[offset : offset+dLen]
		offset += dLen
		dataBlocks[i] = blk
		ecBlocks[i] = rsComputeRemainder(blk, ecLen)
	}

	out := make([]byte, 0, spec.totalBytes)
	for col := range maxDataLen {
		for b := range blockCount {
			if col < len(dataBlocks[b]) {
				out = append(out, dataBlocks[b][col])
			}
		}
	}
	for col := range ecLen {
		for b := range blockCount {
			out = append(out, ecBlocks[b][col])
		}
	}
	return out
}

func drawFunctionPatterns(grid, reserved [][]bool, spec *qrVersionSpec) {
	size := len(grid)
	setFunc := func(x, y int, dark bool) {
		if x >= 0 && x < size && y >= 0 && y < size {
			grid[y][x] = dark
			reserved[y][x] = true
		}
	}

	drawFinder := func(ox, oy int) {
		for dy := -1; dy <= 7; dy++ {
			for dx := -1; dx <= 7; dx++ {
				dark := dx >= 0 && dx <= 6 && dy >= 0 && dy <= 6 &&
					(dx == 0 || dx == 6 || dy == 0 || dy == 6 ||
						(dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4))
				setFunc(ox+dx, oy+dy, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(size-7, 0)
	drawFinder(0, size-7)

	for i := 8; i < size-8; i++ {
		dark := i%2 == 0
		if !reserved[6][i] {
			setFunc(i, 6, dark)
		}
		if !reserved[i][6] {
			setFunc(6, i, dark)
		}
	}

	nAlign := len(spec.align)
	for ay := range nAlign {
		for ax := range nAlign {
			if (ax == 0 && ay == 0) || (ax == nAlign-1 && ay == 0) || (ax == 0 && ay == nAlign-1) {
				continue
			}
			cx, cy := spec.align[ax], spec.align[ay]
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					dark := dx == -2 || dx == 2 || dy == -2 || dy == 2 || (dx == 0 && dy == 0)
					setFunc(cx+dx, cy+dy, dark)
				}
			}
		}
	}

	for i := range 9 {
		reserved[8][i] = true
		reserved[i][8] = true
	}
	for i := range 8 {
		reserved[8][size-1-i] = true
		reserved[size-1-i][8] = true
	}
	setFunc(8, size-8, true)

	if spec.version >= 7 {
		drawVersionBits(grid, reserved, spec.version)
	}
}

func drawVersionBits(grid, reserved [][]bool, version int) {
	size := len(grid)
	rem := version
	for range 12 {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	bits := (version << 12) | rem
	for i := range 18 {
		dark := ((bits >> i) & 1) != 0
		a := size - 11 + (i % 3)
		b := i / 3
		grid[b][a] = dark
		reserved[b][a] = true
		grid[a][b] = dark
		reserved[a][b] = true
	}
}

func placeDataBits(grid, reserved [][]bool, data []byte) {
	size := len(grid)
	bitIdx := 0
	totalBits := len(data) * 8
	y := size - 1
	dir := -1
	for x := size - 1; x > 0; x -= 2 {
		if x == 6 {
			x--
		}
		for y >= 0 && y < size {
			for dx := range 2 {
				cx := x - dx
				if !reserved[y][cx] {
					dark := false
					if bitIdx < totalBits {
						dark = ((data[bitIdx>>3] >> (7 - (bitIdx & 7))) & 1) != 0
						bitIdx++
					}
					grid[y][cx] = dark
				}
			}
			y += dir
		}
		dir = -dir
		y += dir
	}
}

func qrMaskBit(mask, row, col int) bool {
	switch mask {
	case 0:
		return (row+col)%2 == 0
	case 1:
		return row%2 == 0
	case 2:
		return col%3 == 0
	case 3:
		return (row+col)%3 == 0
	case 4:
		return ((row/2)+(col/3))%2 == 0
	case 5:
		return (row*col)%2+(row*col)%3 == 0
	case 6:
		return ((row*col)%2+(row*col)%3)%2 == 0
	case 7:
		return ((row*col)%3+(row+col)%2)%2 == 0
	default:
		return false
	}
}

func applyQRMask(grid, reserved [][]bool, mask int) {
	for r := range grid {
		for c := range grid[r] {
			if !reserved[r][c] && qrMaskBit(mask, r, c) {
				grid[r][c] = !grid[r][c]
			}
		}
	}
}

func drawFormatBits(grid [][]bool, mask int) {
	size := len(grid)
	data := mask & 0x7
	rem := data
	for range 10 {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	bits := ((data << 10) | rem) ^ 0x5412

	xs := [15]int{8, 8, 8, 8, 8, 8, 8, 8, 7, 5, 4, 3, 2, 1, 0}
	ys := [15]int{0, 1, 2, 3, 4, 5, 7, 8, 8, 8, 8, 8, 8, 8, 8}
	for i := range 15 {
		grid[ys[i]][xs[i]] = ((bits >> i) & 1) != 0
	}

	for i := range 8 {
		grid[8][size-1-i] = ((bits >> i) & 1) != 0
	}
	for i := 8; i < 15; i++ {
		grid[size-15+i][8] = ((bits >> i) & 1) != 0
	}
}

func cloneQRGrid(src [][]bool) [][]bool {
	dst := make([][]bool, len(src))
	for i := range src {
		dst[i] = append([]bool(nil), src[i]...)
	}
	return dst
}

func qrPenaltyScore(grid [][]bool) int {
	n := len(grid)
	score := 0
	for r := range n {
		runLen := 1
		for c := 1; c < n; c++ {
			if grid[r][c] == grid[r][c-1] {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for c := range n {
		runLen := 1
		for r := 1; r < n; r++ {
			if grid[r][c] == grid[r-1][c] {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for r := range n - 1 {
		for c := range n - 1 {
			v := grid[r][c]
			if grid[r][c+1] == v && grid[r+1][c] == v && grid[r+1][c+1] == v {
				score += 3
			}
		}
	}
	darkCount := 0
	for r := range n {
		for c := range n {
			if grid[r][c] {
				darkCount++
			}
		}
	}
	total := n * n
	diff := darkCount*20 - total*10
	if diff < 0 {
		diff = -diff
	}
	score += (diff / total) * 10
	return score
}

// RenderQRTerminal formats a QR matrix using Unicode half-blocks with a 2-cell quiet zone.
func RenderQRTerminal(grid [][]bool, ansiColor bool) string {
	n := len(grid)
	if n == 0 {
		return ""
	}
	const quiet = 2
	total := n + quiet*2
	isDark := func(x, y int) bool {
		gx, gy := x-quiet, y-quiet
		if gx < 0 || gx >= n || gy < 0 || gy >= n {
			return false
		}
		return grid[gy][gx]
	}

	var sb strings.Builder
	for y := 0; y < total; y += 2 {
		sb.WriteString("  ")
		if ansiColor {
			sb.WriteString("\x1b[30;47m")
		}
		for x := range total {
			top := isDark(x, y)
			bot := false
			if y+1 < total {
				bot = isDark(x, y+1)
			}
			if ansiColor {
				switch {
				case top && bot:
					sb.WriteRune('█')
				case top && !bot:
					sb.WriteRune('▀')
				case !top && bot:
					sb.WriteRune('▄')
				default:
					sb.WriteByte(' ')
				}
			} else {
				switch {
				case !top && !bot:
					sb.WriteRune('█')
				case !top && bot:
					sb.WriteRune('▀')
				case top && !bot:
					sb.WriteRune('▄')
				default:
					sb.WriteByte(' ')
				}
			}
		}
		if ansiColor {
			sb.WriteString("\x1b[0m")
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// RenderTerminalLines returns the Unicode half-block rows of grid without a
// leading indent so callers on uxlog's 2-column grid can pass each row to Line.
func RenderTerminalLines(grid [][]bool, ansiColor bool) []string {
	rendered := strings.TrimSuffix(RenderQRTerminal(grid, ansiColor), "\n")
	if rendered == "" {
		return nil
	}
	rawLines := strings.Split(rendered, "\n")
	for i, line := range rawLines {
		rawLines[i] = strings.TrimPrefix(line, "  ")
	}
	return rawLines
}
