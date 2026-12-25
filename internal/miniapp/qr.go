package miniapp

import (
	"fmt"
	"strings"
)

// A small QR encoder for the pairing card, byte mode at error correction
// level M, versions 1 to 10. It exists so the pairing QR is drawn by the
// server as inline SVG: no CDN, no client library weight in the page, and
// the token never leaves this process except in the one response the owner
// asked for. Anything longer than version 10 holds is refused rather than
// truncated, because a QR that silently drops its tail pairs nothing.

type qrSpec struct {
	totalCodewords int
	ecPerBlock     int
	// groups of data blocks: count, data codewords per block.
	groups [][2]int
	align  []int
	// remainder bits appended after the interleaved stream.
	remainder int
}

var qrSpecsM = []qrSpec{
	{}, // version 0 does not exist; index by version
	{26, 10, [][2]int{{1, 16}}, nil, 0},
	{44, 16, [][2]int{{1, 28}}, []int{6, 18}, 7},
	{70, 26, [][2]int{{1, 44}}, []int{6, 22}, 7},
	{100, 18, [][2]int{{2, 32}}, []int{6, 26}, 7},
	{134, 24, [][2]int{{2, 43}}, []int{6, 30}, 7},
	{172, 16, [][2]int{{4, 27}}, []int{6, 34}, 7},
	{196, 18, [][2]int{{4, 31}}, []int{6, 22, 38}, 0},
	{242, 22, [][2]int{{2, 38}, {2, 39}}, []int{6, 24, 42}, 0},
	{292, 22, [][2]int{{3, 36}, {2, 37}}, []int{6, 26, 46}, 0},
	{346, 26, [][2]int{{4, 43}, {1, 44}}, []int{6, 28, 50}, 0},
}

func (sp qrSpec) dataCodewords() int {
	n := 0
	for _, g := range sp.groups {
		n += g[0] * g[1]
	}
	return n
}

// qrMatrix encodes payload and returns the module grid, true for dark,
// without quiet zone. The mask is chosen by the standard penalty rules.
func qrMatrix(payload string) ([][]bool, error) {
	data := []byte(payload)
	version := 0
	for v := 1; v < len(qrSpecsM); v++ {
		lengthBits := 8
		if v >= 10 {
			lengthBits = 16
		}
		if 4+lengthBits+8*len(data) <= qrSpecsM[v].dataCodewords()*8 {
			version = v
			break
		}
	}
	if version == 0 {
		return nil, fmt.Errorf("pairing payload is too long for a QR code")
	}
	codewords := qrCodewords(data, version)
	size := 17 + 4*version
	bestScore := -1
	var best [][]bool
	for mask := 0; mask < 8; mask++ {
		grid := qrDraw(codewords, version, size, mask)
		if score := qrPenalty(grid); bestScore < 0 || score < bestScore {
			bestScore, best = score, grid
		}
	}
	return best, nil
}

// qrSVG renders the matrix as a compact inline SVG with a four-module
// quiet zone, dark modules as one path so the response stays small.
func qrSVG(payload string) (string, error) {
	grid, err := qrMatrix(payload)
	if err != nil {
		return "", err
	}
	size := len(grid)
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" role="img" aria-label="Pairing QR code">`, size+8, size+8)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#fff"/><path fill="#111" d="`, size+8, size+8)
	for y, row := range grid {
		for x, dark := range row {
			if dark {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String(), nil
}

type bitBuffer struct{ bits []bool }

func (b *bitBuffer) put(value, length int) {
	for i := length - 1; i >= 0; i-- {
		b.bits = append(b.bits, value>>i&1 == 1)
	}
}

func qrCodewords(data []byte, version int) []byte {
	sp := qrSpecsM[version]
	capacity := sp.dataCodewords() * 8
	var buf bitBuffer
	buf.put(0b0100, 4) // byte mode
	if version >= 10 {
		buf.put(len(data), 16)
	} else {
		buf.put(len(data), 8)
	}
	for _, c := range data {
		buf.put(int(c), 8)
	}
	terminator := capacity - len(buf.bits)
	if terminator > 4 {
		terminator = 4
	}
	buf.put(0, terminator)
	for len(buf.bits)%8 != 0 {
		buf.bits = append(buf.bits, false)
	}
	pads := []int{0xEC, 0x11}
	for i := 0; len(buf.bits) < capacity; i++ {
		buf.put(pads[i%2], 8)
	}
	dataCW := make([]byte, sp.dataCodewords())
	for i := range dataCW {
		for j := 0; j < 8; j++ {
			if buf.bits[i*8+j] {
				dataCW[i] |= 1 << (7 - j)
			}
		}
	}
	// Split into blocks, compute each block's error correction, then
	// interleave data first and correction after, column by column.
	type block struct{ data, ec []byte }
	var blocks []block
	offset := 0
	for _, g := range sp.groups {
		for i := 0; i < g[0]; i++ {
			d := dataCW[offset : offset+g[1]]
			offset += g[1]
			blocks = append(blocks, block{d, qrErrorCorrection(d, sp.ecPerBlock)})
		}
	}
	out := make([]byte, 0, sp.totalCodewords)
	longest := 0
	for _, bl := range blocks {
		if len(bl.data) > longest {
			longest = len(bl.data)
		}
	}
	for i := 0; i < longest; i++ {
		for _, bl := range blocks {
			if i < len(bl.data) {
				out = append(out, bl.data[i])
			}
		}
	}
	for i := 0; i < sp.ecPerBlock; i++ {
		for _, bl := range blocks {
			out = append(out, bl.ec[i])
		}
	}
	return out
}

// Galois field arithmetic over GF(256) with primitive polynomial 0x11D.
var gfExp [512]byte
var gfLog [256]byte

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func qrErrorCorrection(data []byte, ecLen int) []byte {
	// Generator polynomial: product of (x - alpha^i) for i in [0, ecLen).
	gen := []byte{1}
	for i := 0; i < ecLen; i++ {
		next := make([]byte, len(gen)+1)
		for j, c := range gen {
			next[j] ^= gfMul(c, gfExp[i])
			next[j+1] ^= c
		}
		gen = next
	}
	// gen is lowest degree first; reverse for the division below.
	for i, j := 0, len(gen)-1; i < j; i, j = i+1, j-1 {
		gen[i], gen[j] = gen[j], gen[i]
	}
	rem := make([]byte, ecLen)
	for _, c := range data {
		factor := c ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		for i := 0; i < ecLen; i++ {
			rem[i] ^= gfMul(gen[i+1], factor)
		}
	}
	return rem
}

func qrDraw(codewords []byte, version, size, mask int) [][]bool {
	grid := make([][]bool, size)
	reserved := make([][]bool, size)
	for i := range grid {
		grid[i] = make([]bool, size)
		reserved[i] = make([]bool, size)
	}
	set := func(x, y int, dark bool) {
		if x >= 0 && x < size && y >= 0 && y < size {
			grid[y][x] = dark
			reserved[y][x] = true
		}
	}
	// Finder patterns with separators, drawn as a 9x9 area clipped by edges.
	for _, corner := range [][2]int{{0, 0}, {size - 7, 0}, {0, size - 7}} {
		for dy := -1; dy < 8; dy++ {
			for dx := -1; dx < 8; dx++ {
				x, y := corner[0]+dx, corner[1]+dy
				dark := dx >= 0 && dx < 7 && dy >= 0 && dy < 7 &&
					(dx == 0 || dx == 6 || dy == 0 || dy == 6 ||
						(dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4))
				set(x, y, dark)
			}
		}
	}
	// Timing patterns.
	for i := 8; i < size-8; i++ {
		set(i, 6, i%2 == 0)
		set(6, i, i%2 == 0)
	}
	// Alignment patterns, skipping the three that would overlap finders.
	centers := qrSpecsM[version].align
	for _, cy := range centers {
		for _, cx := range centers {
			if (cx == centers[0] && cy == centers[0]) ||
				(cx == centers[len(centers)-1] && cy == centers[0]) ||
				(cx == centers[0] && cy == centers[len(centers)-1]) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					ring := dx == -2 || dx == 2 || dy == -2 || dy == 2
					set(cx+dx, cy+dy, ring || (dx == 0 && dy == 0))
				}
			}
		}
	}
	// Reserve format information areas and the dark module.
	for i := 0; i < 9; i++ {
		reserved[8][i] = true
		reserved[i][8] = true
	}
	for i := 0; i < 8; i++ {
		reserved[8][size-1-i] = true
		reserved[size-1-i][8] = true
	}
	set(8, size-8, true)
	// Version information for version 7 and up.
	if version >= 7 {
		info := qrVersionInfo(version)
		for i := 0; i < 18; i++ {
			bit := info>>i&1 == 1
			set(i/3, size-11+i%3, bit)
			set(size-11+i%3, i/3, bit)
		}
	}
	// Data placement: two-column strips from the bottom right, skipping
	// column 6, alternating direction, masked as placed.
	var bits []bool
	for _, c := range codewords {
		for i := 7; i >= 0; i-- {
			bits = append(bits, c>>i&1 == 1)
		}
	}
	for i := 0; i < qrSpecsM[version].remainder; i++ {
		bits = append(bits, false)
	}
	idx := 0
	upward := true
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for step := 0; step < size; step++ {
			y := step
			if upward {
				y = size - 1 - step
			}
			for _, x := range []int{right, right - 1} {
				if reserved[y][x] {
					continue
				}
				dark := false
				if idx < len(bits) {
					dark = bits[idx]
					idx++
				}
				if qrMaskBit(mask, x, y) {
					dark = !dark
				}
				grid[y][x] = dark
			}
		}
		upward = !upward
	}
	// Format information, both copies. Error correction level M is 00.
	// Around the top-left finder the bits run least significant first down
	// column 8 and most significant first along row 8, both skipping the
	// timing module at index 6. The second copy mirrors that along the
	// top-right row and the bottom-left column, where the dark module
	// overwrites its bit.
	format := qrFormatInfo(mask)
	for i := 0; i < 8; i++ {
		voffset, hoffset := 0, 0
		if i >= 6 {
			voffset, hoffset = 1, 1
		}
		grid[i+voffset][8] = format>>i&1 == 1
		grid[8][i+hoffset] = format>>(14-i)&1 == 1
		grid[8][size-1-i] = format>>i&1 == 1
		grid[size-1-i][8] = format>>(14-i)&1 == 1
	}
	grid[size-8][8] = true
	return grid
}

func qrFormatInfo(mask int) int {
	data := mask // EC level M indicator bits are 00, so data is just the mask.
	return ((data << 10) | qrBCHRemainder(data<<10, 0x537, 10)) ^ 0x5412
}

// qrBCHRemainder divides value by the generator polynomial, returning the
// low degree bits. Format and version information are both BCH codes.
func qrBCHRemainder(value, generator, degree int) int {
	rem := value
	for bit := 30; bit >= degree; bit-- {
		if rem>>bit&1 == 1 {
			rem ^= generator << (bit - degree)
		}
	}
	return rem & ((1 << degree) - 1)
}

func qrVersionInfo(version int) int {
	return version<<12 | qrBCHRemainder(version<<12, 0x1F25, 12)
}

func qrMaskBit(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return (x*y)%2+(x*y)%3 == 0
	case 6:
		return ((x*y)%2+(x*y)%3)%2 == 0
	default:
		return ((x+y)%2+(x*y)%3)%2 == 0
	}
}

// qrPenalty scores a candidate by the four standard mask evaluation rules.
func qrPenalty(grid [][]bool) int {
	size := len(grid)
	score := 0
	lines := make([][]bool, 0, 2*size)
	lines = append(lines, grid...)
	for x := 0; x < size; x++ {
		col := make([]bool, size)
		for y := 0; y < size; y++ {
			col[y] = grid[y][x]
		}
		lines = append(lines, col)
	}
	for _, line := range lines {
		run := 1
		for i := 1; i <= size; i++ {
			if i < size && line[i] == line[i-1] {
				run++
				continue
			}
			if run >= 5 {
				score += 3 + run - 5
			}
			run = 1
		}
		// Finder-like pattern with a four-module light run on either side.
		for i := 0; i+11 <= size; i++ {
			pattern := 0
			for j := 0; j < 11; j++ {
				pattern <<= 1
				if line[i+j] {
					pattern |= 1
				}
			}
			if pattern == 0b10111010000 || pattern == 0b00001011101 {
				score += 40
			}
		}
	}
	for y := 0; y+1 < size; y++ {
		for x := 0; x+1 < size; x++ {
			if grid[y][x] == grid[y][x+1] && grid[y][x] == grid[y+1][x] && grid[y][x] == grid[y+1][x+1] {
				score += 3
			}
		}
	}
	dark := 0
	for _, row := range grid {
		for _, cell := range row {
			if cell {
				dark++
			}
		}
	}
	percent := dark * 100 / (size * size)
	deviation := percent - 50
	if deviation < 0 {
		deviation = -deviation
	}
	score += deviation / 5 * 10
	return score
}
