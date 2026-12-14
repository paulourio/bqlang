package syntax

import (
	"sort"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// Position represents a 0-based line and UTF-16 code unit offset, matching LSP 3.17.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range represents a half-open UTF-16 span [Start, End) in a document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// TextChange represents an LSP TextDocumentContentChangeEvent.
// If Range is nil, Text replaces the entire document.
type TextChange struct {
	Range *Range `json:"range,omitempty"`
	Text  string `json:"text"`
}

// ByteSpan represents a half-open byte range [Start, End) in a string.
type ByteSpan struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

const lineChunkTarget = 256

type lineInfo struct {
	start    int
	end      int
	nonASCII bool
}

// lineChunk holds an immutable block of consecutive lines whose byte offsets
// are stored relative to the referencing lineChunkRef's byteBase.
// Every non-final chunk ends immediately after a line terminator so chunks
// outside an edited region can be shared verbatim across document edits.
type lineChunk struct {
	lines   []lineInfo
	byteLen int
}

type lineChunkRef struct {
	byteBase  int
	startLine int
	chunk     *lineChunk
}

// LineIndex maps between UTF-8 byte offsets and LSP 0-based UTF-16 Positions.
// LineIndex values are immutable and safe for concurrent reads across snapshots.
type LineIndex struct {
	src          string
	lineCount    int
	lineCapacity int // Sum of line slice capacities across chunks.
	chunks       []lineChunkRef
}

// NewLineIndex builds a line and UTF-16 offset index for src, treating
// "\r\n", "\n", and "\r" as line terminators.
func NewLineIndex(src string) *LineIndex {
	chunks, lineCount, lineCapacity := buildLineChunks(src, 0, 0, true)

	return &LineIndex{
		src:          src,
		lineCount:    lineCount,
		lineCapacity: lineCapacity,
		chunks:       chunks,
	}
}

// buildLineChunks indexes seg into immutable lineChunk blocks starting at
// baseByte and baseLine. When includeFinalLine is true (indexing through EOF),
// the trailing line after the last terminator (or the sole empty line for "")
// is included. When includeFinalLine is false, seg must be empty or end with
// a complete line terminator.
func buildLineChunks(seg string, baseByte, baseLine int, includeFinalLine bool) ([]lineChunkRef, int, int) {
	if len(seg) == 0 {
		if !includeFinalLine {
			return nil, 0, 0
		}

		c := &lineChunk{
			lines: []lineInfo{{start: 0, end: 0}},
		}

		return []lineChunkRef{{byteBase: baseByte, startLine: baseLine, chunk: c}}, 1, 1
	}

	estLines := estimateLineCount(seg)
	estChunks := max(1, (estLines+lineChunkTarget-1)/lineChunkTarget)
	chunks := make([]lineChunkRef, 0, estChunks)

	totalLines, lineCapacity := 0, 0
	for pos := 0; pos < len(seg); {
		rem := max(1, estLines-totalLines)
		chunk, nextPos := scanLineChunk(seg, pos, min(rem, lineChunkTarget), includeFinalLine)
		if len(chunk.lines) == 0 {
			break
		}

		chunks = append(chunks, lineChunkRef{
			byteBase:  baseByte + pos,
			startLine: baseLine + totalLines,
			chunk:     chunk,
		})
		totalLines += len(chunk.lines)
		lineCapacity += cap(chunk.lines)
		pos = nextPos
	}

	return chunks, totalLines, lineCapacity
}

func estimateLineCount(seg string) int {
	n := strings.Count(seg, "\n") + 1
	if n == 1 && strings.IndexByte(seg, '\r') >= 0 {
		return strings.Count(seg, "\r") + 1
	}

	return n
}

func scanLineChunk(seg string, chunkStart, capHint int, includeFinalLine bool) (*lineChunk, int) {
	lines := make([]lineInfo, 0, max(capHint, 1))
	lineStart := chunkStart
	nonASCII := false
	i := chunkStart

	for i < len(seg) {
		b := seg[i]
		if b == '\r' || b == '\n' {
			lines = append(lines, lineInfo{
				start:    lineStart - chunkStart,
				end:      i - chunkStart,
				nonASCII: nonASCII,
			})
			if b == '\r' && i+1 < len(seg) && seg[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			lineStart = i
			nonASCII = false

			// At EOF the scan must append the trailing empty line here.
			// The outer loop has no remaining byte to start another chunk.
			if len(lines) >= lineChunkTarget && i < len(seg) {
				return &lineChunk{lines: lines, byteLen: i - chunkStart}, i
			}

			continue
		}

		if b >= 0x80 {
			nonASCII = true
		}
		i++
	}

	if includeFinalLine {
		lines = append(lines, lineInfo{
			start:    lineStart - chunkStart,
			end:      len(seg) - chunkStart,
			nonASCII: nonASCII,
		})
	}

	return &lineChunk{lines: lines, byteLen: len(seg) - chunkStart}, len(seg)
}

// Edit returns a new LineIndex for newSrc where byte range [start, end) of li's
// source was replaced by insLen bytes. Unchanged line chunks before and after
// the edit are shared without copying, leaving li untouched.
func (li *LineIndex) Edit(newSrc string, start, end, insLen int) *LineIndex {
	if li == nil || len(li.chunks) == 0 {
		return NewLineIndex(newSrc)
	}

	oldSrc := li.src
	delta := insLen - (end - start)
	if start < 0 || end < start || end > len(oldSrc) || len(newSrc) != len(oldSrc)+delta {
		return NewLineIndex(newSrc)
	}

	if start == end && insLen == 0 {
		next := *li
		next.src = newSrc
		return &next
	}

	// Single-chunk documents are small (<= 256 lines); rebuilding directly avoids
	// slice splice overhead.
	if len(li.chunks) == 1 {
		return NewLineIndex(newSrc)
	}

	// Expand across any adjacent '\r' / '\n' that could split or merge a CRLF pair.
	dirtyStart, dirtyEnd := start, end
	if dirtyStart > 0 && oldSrc[dirtyStart-1] == '\r' {
		dirtyStart--
	}
	if dirtyEnd < len(oldSrc) && oldSrc[dirtyEnd] == '\n' {
		dirtyEnd++
	}

	firstChunk := li.chunkIndexForByte(dirtyStart)
	lastChunk := li.chunkIndexForByte(dirtyEnd)

	regionStart := li.chunks[firstChunk].byteBase
	oldRegionEnd := li.chunks[lastChunk].byteBase + li.chunks[lastChunk].chunk.byteLen
	newRegionEnd := oldRegionEnd + delta
	if newRegionEnd < regionStart || newRegionEnd > len(newSrc) {
		return NewLineIndex(newSrc)
	}

	toEOF := lastChunk == len(li.chunks)-1
	seg := newSrc[regionStart:newRegionEnd]
	if !toEOF && len(seg) > 0 && seg[len(seg)-1] != '\n' && seg[len(seg)-1] != '\r' {
		return NewLineIndex(newSrc)
	}

	baseLine := li.chunks[firstChunk].startLine
	midChunks, midLines, capacityDelta := buildLineChunks(seg, regionStart, baseLine, toEOF)

	oldMidLines := 0
	for i := firstChunk; i <= lastChunk; i++ {
		oldMidLines += len(li.chunks[i].chunk.lines)
		capacityDelta -= cap(li.chunks[i].chunk.lines)
	}
	lineDelta := midLines - oldMidLines

	suffixCount := len(li.chunks) - (lastChunk + 1)
	outChunks := make([]lineChunkRef, 0, firstChunk+len(midChunks)+suffixCount)
	outChunks = append(outChunks, li.chunks[:firstChunk]...)
	outChunks = append(outChunks, midChunks...)
	for _, ref := range li.chunks[lastChunk+1:] {
		ref.byteBase += delta
		ref.startLine += lineDelta
		outChunks = append(outChunks, ref)
	}

	if len(outChunks) == 0 {
		return NewLineIndex(newSrc)
	}

	return &LineIndex{
		src:          newSrc,
		lineCount:    li.lineCount + lineDelta,
		lineCapacity: li.lineCapacity + capacityDelta,
		chunks:       outChunks,
	}
}

// EstimatedBytes returns an approximate Go heap byte footprint of li's index
// structures (excluding the source string backing array).
func (li *LineIndex) EstimatedBytes() int {
	if li == nil {
		return 0
	}

	return int(unsafe.Sizeof(*li)) + cap(li.chunks)*int(unsafe.Sizeof(lineChunkRef{})) +
		len(li.chunks)*int(unsafe.Sizeof(lineChunk{})) + li.lineCapacity*int(unsafe.Sizeof(lineInfo{}))
}

func (li *LineIndex) chunkIndexForByte(offset int) int {
	if len(li.chunks) <= 1 || offset <= 0 {
		return 0
	}

	return max(sort.Search(len(li.chunks), func(i int) bool {
		return li.chunks[i].byteBase > offset
	})-1, 0)
}

func (li *LineIndex) chunkIndexForLine(line int) int {
	if len(li.chunks) <= 1 || line <= 0 {
		return 0
	}

	return max(sort.Search(len(li.chunks), func(i int) bool {
		return li.chunks[i].startLine > line
	})-1, 0)
}

func (li *LineIndex) lineInfoAt(line int) (base int, info lineInfo) {
	ci := li.chunkIndexForLine(line)
	ref := li.chunks[ci]

	return ref.byteBase, ref.chunk.lines[line-ref.startLine]
}

// LineCount returns the number of lines in the indexed document (at least 1).
func (li *LineIndex) LineCount() int {
	if li == nil {
		return 1
	}

	return li.lineCount
}

// ByteLen returns the total byte length of the indexed document.
func (li *LineIndex) ByteLen() int {
	if li == nil {
		return 0
	}

	return len(li.src)
}

// LineStart returns the starting byte offset of the 0-based line, clamped to [0, len(src)].
func (li *LineIndex) LineStart(line int) int {
	if li == nil || line < 0 {
		return 0
	}
	if line >= li.lineCount {
		return len(li.src)
	}

	base, info := li.lineInfoAt(line)

	return base + info.start
}

// LineEnd returns the exclusive content end byte offset (before any line terminator)
// of the 0-based line, clamped to [0, len(src)].
func (li *LineIndex) LineEnd(line int) int {
	if li == nil || line < 0 {
		return 0
	}
	if line >= li.lineCount {
		return len(li.src)
	}

	base, info := li.lineInfoAt(line)

	return base + info.end
}

// PositionAt converts a 0-based byte offset into an LSP UTF-16 Position.
// Offsets out of range are clamped; offsets inside a multi-byte UTF-8 rune
// or CRLF terminator snap cleanly to a valid boundary.
func (li *LineIndex) PositionAt(offset int) Position {
	if li == nil || offset <= 0 {
		return Position{}
	}
	if offset > len(li.src) {
		offset = len(li.src)
	}

	ci := li.chunkIndexForByte(offset)
	ref := li.chunks[ci]
	rel := offset - ref.byteBase
	lines := ref.chunk.lines

	localIdx := max(sort.Search(len(lines), func(i int) bool {
		return lines[i].start > rel
	})-1, 0)

	return li.positionInLine(ref.startLine+localIdx, ref.byteBase, lines[localIdx], offset)
}

// PositionFrom is PositionAt for offsets visited in increasing order: it
// steps forward from line hint, the line PositionFrom returned for an
// earlier offset, instead of searching every line, and returns the
// offset's line as the next hint. A hint past offset falls back to the
// search, so any hint gives PositionAt's answer.
func (li *LineIndex) PositionFrom(offset, hint int) (Position, int) {
	if li == nil || offset <= 0 {
		return Position{}, 0
	}

	offset = min(offset, len(li.src))
	if hint < 0 || hint >= li.lineCount {
		pos := li.PositionAt(offset)

		return pos, pos.Line
	}

	ci := li.chunkIndexForLine(hint)
	ref := li.chunks[ci]
	localIdx := hint - ref.startLine
	if ref.byteBase+ref.chunk.lines[localIdx].start > offset {
		pos := li.PositionAt(offset)

		return pos, pos.Line
	}

	// Step forward across chunks if offset moved past the hinted chunk.
	for ci+1 < len(li.chunks) && li.chunks[ci+1].byteBase <= offset {
		ci++
		ref = li.chunks[ci]
		localIdx = 0
	}

	lines := ref.chunk.lines
	rel := offset - ref.byteBase
	for localIdx+1 < len(lines) && lines[localIdx+1].start <= rel {
		localIdx++
	}

	lineIdx := ref.startLine + localIdx

	return li.positionInLine(lineIdx, ref.byteBase, lines[localIdx], offset), lineIdx
}

// positionInLine returns the position of offset, a byte offset in line lineIdx.
func (li *LineIndex) positionInLine(lineIdx, base int, info lineInfo, offset int) Position {
	start := base + info.start
	end := base + info.end
	limit := min(offset, end)
	if !info.nonASCII {
		return Position{
			Line:      lineIdx,
			Character: limit - start,
		}
	}

	char := utf16ColumnsUpTo(li.src[start:end], limit-start)

	return Position{
		Line:      lineIdx,
		Character: char,
	}
}

// ByteOffset converts an LSP UTF-16 Position to a clamped 0-based byte offset
// that never splits a valid multi-byte UTF-8 rune or CRLF sequence.
func (li *LineIndex) ByteOffset(pos Position) int {
	if li == nil || pos.Line < 0 {
		return 0
	}
	if pos.Line >= li.lineCount {
		return len(li.src)
	}

	base, info := li.lineInfoAt(pos.Line)
	start := base + info.start
	end := base + info.end
	if pos.Character <= 0 {
		return start
	}
	if !info.nonASCII {
		if pos.Character >= end-start {
			return end
		}

		return start + pos.Character
	}

	return start + byteAtUTF16Col(li.src[start:end], pos.Character)
}

// RangeAt converts a half-open byte span [start, end) into an LSP UTF-16 Range.
func (li *LineIndex) RangeAt(start, end int) Range {
	end = max(end, start)

	return Range{
		Start: li.PositionAt(start),
		End:   li.PositionAt(end),
	}
}

// ByteRange converts an LSP UTF-16 Range into a clamped half-open byte span [start, end).
func (li *LineIndex) ByteRange(r Range) (start, end int) {
	start = li.ByteOffset(r.Start)
	end = max(li.ByteOffset(r.End), start)

	return start, end
}

// ByteOffsetFromGoogleSQL converts a 1-based GoogleSQL (line, col) error location
// (using 8-column tab stops and 1 column per UTF-8 code point) into a 0-based byte offset.
func (li *LineIndex) ByteOffsetFromGoogleSQL(line, col int) int {
	if li == nil || line <= 0 {
		return 0
	}
	if line > li.lineCount {
		return len(li.src)
	}

	base, info := li.lineInfoAt(line - 1)
	start := base + info.start
	end := base + info.end
	if col <= 1 {
		return start
	}

	return start + byteAtGoogleSQLCol(li.src[start:end], col)
}

// Apply applies incremental or full-document TextChanges sequentially to the indexed
// document, returning the updated source text and a refreshed LineIndex.
func (li *LineIndex) Apply(changes []TextChange) (string, *LineIndex) {
	if len(changes) == 0 {
		if li != nil {
			return li.src, li
		}

		return "", NewLineIndex("")
	}

	cur := ""
	curIdx := li
	if curIdx != nil {
		cur = curIdx.src
	}

	for _, ch := range changes {
		if ch.Range == nil {
			cur = ch.Text
			curIdx = nil
			continue
		}
		if curIdx == nil {
			curIdx = NewLineIndex(cur)
		}
		start, end := curIdx.ByteRange(*ch.Range)
		cur = cur[:start] + ch.Text + cur[end:]
		curIdx = curIdx.Edit(cur, start, end, len(ch.Text))
	}

	if curIdx == nil {
		curIdx = NewLineIndex(cur)
	}

	return cur, curIdx
}

// ApplyChanges applies incremental or full-document TextChanges sequentially to src
// using li when it matches src, returning the updated source text and a new LineIndex.
func (li *LineIndex) ApplyChanges(src string, changes []TextChange) (string, *LineIndex) {
	base := li
	if base == nil || base.src != src {
		base = NewLineIndex(src)
	}

	return base.Apply(changes)
}

// ApplyChanges applies incremental or full-document TextChanges sequentially to src
// and returns the updated source text along with its new LineIndex.
func ApplyChanges(src string, changes []TextChange) (string, *LineIndex) {
	return NewLineIndex(src).Apply(changes)
}

func utf16ColumnsUpTo(line string, byteLimit int) int {
	u16 := 0
	for i := 0; i < len(line); {
		r, size := utf8.DecodeRuneInString(line[i:])
		if i+size > byteLimit {
			break
		}
		if r > 0xFFFF {
			u16 += 2
		} else {
			u16++
		}
		i += size
	}

	return u16
}

func byteAtUTF16Col(line string, targetCol int) int {
	i := 0
	u16 := 0
	for i < len(line) && u16 < targetCol {
		r, size := utf8.DecodeRuneInString(line[i:])
		units := 1
		if r > 0xFFFF {
			units = 2
		}
		if u16+units > targetCol {
			break
		}
		u16 += units
		i += size
	}

	return i
}

func byteAtGoogleSQLCol(line string, targetCol int) int {
	i := 0
	currCol := 1
	for i < len(line) && currCol < targetCol {
		if line[i] == '\t' {
			nextCol := ((currCol-1)/8+1)*8 + 1
			if nextCol > targetCol {
				break
			}
			currCol = nextCol
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(line[i:])
		currCol++
		i += size
	}

	return i
}
