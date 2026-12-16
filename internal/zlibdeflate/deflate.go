// Package zlibdeflate is a pure-Go port of zlib 1.3.1's compressor
// (deflate.c and trees.c), built so its output is byte-for-byte what zlib
// produces for the same parameters and the same sequence of deflate()
// calls: the same lazy-match configuration table, hash function, block
// splitting, stored/fixed/dynamic choice and flush handling. It exposes
// zlib's own z_stream-style API (input and output windows that the caller
// refills between calls) because zlib's output depends on how much output
// space each call had (stored blocks and flush markers are sized by it).
//
// Only the compressor is here; inflating is left to compress/flate.
package zlibdeflate

import (
	"encoding/binary"
	"hash/crc32"
	"math/bits"
)

// Flush values (zlib.h).
const (
	NoFlush      = 0
	PartialFlush = 1
	SyncFlush    = 2
	FullFlush    = 3
	Finish       = 4
	Block        = 5
)

// Return codes (zlib.h).
const (
	OK          = 0
	StreamEnd   = 1
	StreamError = -2
	DataError   = -3
	BufError    = -5
)

// Strategies (zlib.h).
const (
	DefaultStrategy = 0
	Filtered        = 1
	HuffmanOnly     = 2
	RLE             = 3
	Fixed           = 4

	DefaultCompression = -1
)

// The one place zlib's compressed output changed between 1.2.12 and
// 1.3.1: with Z_FIXED, 1.2.12 stores a block only when that beats both
// the dynamic and the fixed encoding (and otherwise always emits fixed),
// while 1.2.13 and later store whenever that beats the fixed encoding.
// FixedRule1212 is the default because it is what a Node linked against
// zlib 1.2.12 (e.g. macOS's system libz, as Homebrew's node is) emits.
const (
	FixedRule1212 = 0
	FixedRule1213 = 1
)

const (
	minMatch    = 3
	maxMatch    = 258
	lengthCodes = 29
	literals    = 256
	lCodes      = literals + 1 + lengthCodes
	dCodes      = 30
	blCodes     = 19
	heapSize    = 2*lCodes + 1
	maxBits     = 15
	bufSize     = 16

	initState   = 42
	gzipState   = 57
	busyState   = 113
	finishState = 666

	minLookahead = maxMatch + minMatch + 1
	winInit      = maxMatch
	tooFar       = 4096
	maxStored    = 65535
	maxMemLevel  = 9
	presetDict   = 0x20
	zDeflated    = 8
)

type blockState int

const (
	needMore blockState = iota
	blockDone
	finishStarted
	finishDone
)

const (
	fnStored = iota
	fnFast
	fnSlow
)

type config struct {
	goodLength, maxLazy, niceLength, maxChain int
	fn                                        int
}

var configurationTable = [10]config{
	{0, 0, 0, 0, fnStored},
	{4, 4, 8, 4, fnFast},
	{4, 5, 16, 8, fnFast},
	{4, 6, 32, 32, fnFast},
	{4, 4, 16, 16, fnSlow},
	{8, 16, 32, 32, fnSlow},
	{8, 16, 128, 128, fnSlow},
	{8, 32, 128, 256, fnSlow},
	{32, 128, 258, 1024, fnSlow},
	{32, 258, 258, 4096, fnSlow},
}

func rank(f int) int {
	if f > 4 {
		return f*2 - 9
	}
	return f * 2
}

// Stream is a z_stream plus its deflate_state.
type Stream struct {
	in     []byte
	inPos  int
	out    []byte
	outPos int

	TotalIn  uint64
	TotalOut uint64
	Adler    uint32

	// OSCode is the gzip header's OS byte (zutil.h OS_CODE).
	OSCode byte

	// FixedRule picks how a Z_FIXED block chooses between stored and
	// fixed-Huffman encoding; see FixedRule1212.
	FixedRule int

	status         int
	pendingBuf     []byte
	pendingBufSize int
	pendingOut     int
	pending        int
	wrap           int
	lastFlush      int

	wSize, wBits, wMask int
	window              []byte
	windowSize          int
	prev                []uint16
	head                []uint16

	insH      uint32
	hashSize  int
	hashBits  uint32
	hashMask  uint32
	hashShift uint32

	blockStart int

	matchLength    int
	prevMatch      int
	matchAvailable bool
	strstart       int
	matchStart     int
	lookahead      int
	prevLength     int
	maxChainLength int
	maxLazyMatch   int
	level          int
	strategy       int
	goodMatch      int
	niceMatch      int

	dynLtree [heapSize]ctData
	dynDtree [2*dCodes + 1]ctData
	blTree   [2*blCodes + 1]ctData
	lDesc    treeDesc
	dDesc    treeDesc
	blDesc   treeDesc

	blCount [maxBits + 1]uint16
	heap    [2*lCodes + 1]int
	heapLen int
	heapMax int
	depth   [2*lCodes + 1]uint8

	symBuf     []byte
	litBufsize int
	symNext    int
	symEnd     int

	optLen    uint64
	staticLen uint64
	matches   int
	insert    int

	biBuf   uint16
	biValid int

	highWater int
}

// NewStream is deflateInit2(). windowBits follows zlib: 8..15 for a zlib
// wrapper, -8..-15 for raw deflate, 24..31 for gzip. It returns nil and
// StreamError for parameters zlib would reject.
func NewStream(level, windowBits, memLevel, strategy int) (*Stream, int) {
	wrap := 1
	if level == DefaultCompression {
		level = 6
	}
	if windowBits < 0 {
		wrap = 0
		if windowBits < -15 {
			return nil, StreamError
		}
		windowBits = -windowBits
	} else if windowBits > 15 {
		wrap = 2
		windowBits -= 16
	}
	if memLevel < 1 || memLevel > maxMemLevel || windowBits < 8 || windowBits > 15 ||
		level < 0 || level > 9 || strategy < 0 || strategy > Fixed || (windowBits == 8 && wrap != 1) {
		return nil, StreamError
	}
	if windowBits == 8 {
		windowBits = 9
	}
	s := &Stream{OSCode: 3}
	s.status = initState
	s.wrap = wrap
	s.wBits = windowBits
	s.wSize = 1 << s.wBits
	s.wMask = s.wSize - 1

	s.hashBits = uint32(memLevel) + 7
	s.hashSize = 1 << s.hashBits
	s.hashMask = uint32(s.hashSize) - 1
	s.hashShift = (s.hashBits + minMatch - 1) / minMatch

	s.window = make([]byte, s.wSize*2)
	s.prev = make([]uint16, s.wSize)
	s.head = make([]uint16, s.hashSize)
	s.highWater = 0

	s.litBufsize = 1 << (memLevel + 6)
	s.pendingBuf = make([]byte, s.litBufsize*4)
	s.pendingBufSize = s.litBufsize * 4
	// sym_buf overlays pending_buf exactly as in zlib.
	s.symBuf = s.pendingBuf[s.litBufsize:]
	s.symEnd = (s.litBufsize - 1) * 3

	s.level = level
	s.strategy = strategy
	s.Reset()
	return s, OK
}

// SetInput replaces next_in/avail_in.
func (s *Stream) SetInput(b []byte) { s.in, s.inPos = b, 0 }

// SetOutput replaces next_out/avail_out.
func (s *Stream) SetOutput(b []byte) { s.out, s.outPos = b, 0 }

// AvailIn is avail_in.
func (s *Stream) AvailIn() int { return len(s.in) - s.inPos }

// AvailOut is avail_out.
func (s *Stream) AvailOut() int { return len(s.out) - s.outPos }

// Written is how many bytes of the current output window were filled.
func (s *Stream) Written() int { return s.outPos }

func (s *Stream) maxDist() int { return s.wSize - minLookahead }

func (s *Stream) clearHash() {
	clear(s.head)
}

func (s *Stream) slideHash() {
	wsize := uint16(s.wSize)
	for i, m := range s.head {
		if m >= wsize {
			s.head[i] = m - wsize
		} else {
			s.head[i] = 0
		}
	}
	for i, m := range s.prev {
		if m >= wsize {
			s.prev[i] = m - wsize
		} else {
			s.prev[i] = 0
		}
	}
}

func (s *Stream) updateHash(h uint32, c byte) uint32 {
	return ((h << s.hashShift) ^ uint32(c)) & s.hashMask
}

func (s *Stream) insertString(str int) int {
	s.insH = ((s.insH << s.hashShift) ^ uint32(s.window[str+minMatch-1])) & s.hashMask
	h := s.head[s.insH]
	s.prev[str&s.wMask] = h
	s.head[s.insH] = uint16(str)
	return int(h)
}

// readBuf is read_buf(): copy up to size input bytes into dst, updating
// the running check value.
func (s *Stream) readBuf(dst []byte, size int) int {
	n := len(s.in) - s.inPos
	if n > size {
		n = size
	}
	if n == 0 {
		return 0
	}
	src := s.in[s.inPos : s.inPos+n]
	copy(dst[:n], src)
	if s.wrap == 1 {
		s.Adler = adler32Update(s.Adler, src)
	} else if s.wrap == 2 {
		s.Adler = crc32.Update(s.Adler, crc32.IEEETable, src)
	}
	s.inPos += n
	s.TotalIn += uint64(n)
	return n
}

func (s *Stream) fillWindow() {
	wsize := s.wSize
	for {
		more := s.windowSize - s.lookahead - s.strstart

		if s.strstart >= wsize+s.maxDist() {
			copy(s.window[:wsize-more], s.window[wsize:wsize+wsize-more])
			s.matchStart -= wsize
			s.strstart -= wsize
			s.blockStart -= wsize
			if s.insert > s.strstart {
				s.insert = s.strstart
			}
			s.slideHash()
			more += wsize
		}
		if s.AvailIn() == 0 {
			break
		}

		pos := s.strstart + s.lookahead
		n := s.readBuf(s.window[pos:pos+more], more)
		s.lookahead += n

		if s.lookahead+s.insert >= minMatch {
			str := s.strstart - s.insert
			s.insH = uint32(s.window[str])
			s.insH = s.updateHash(s.insH, s.window[str+1])
			for s.insert != 0 {
				s.insH = s.updateHash(s.insH, s.window[str+minMatch-1])
				s.prev[str&s.wMask] = s.head[s.insH]
				s.head[s.insH] = uint16(str)
				str++
				s.insert--
				if s.lookahead+s.insert < minMatch {
					break
				}
			}
		}
		if !(s.lookahead < minLookahead && s.AvailIn() != 0) {
			break
		}
	}

	if s.highWater < s.windowSize {
		curr := s.strstart + s.lookahead
		if s.highWater < curr {
			init := s.windowSize - curr
			if init > winInit {
				init = winInit
			}
			clear(s.window[curr : curr+init])
			s.highWater = curr + init
		} else if s.highWater < curr+winInit {
			init := curr + winInit - s.highWater
			if init > s.windowSize-s.highWater {
				init = s.windowSize - s.highWater
			}
			clear(s.window[s.highWater : s.highWater+init])
			s.highWater += init
		}
	}
}

// SetDictionary is deflateSetDictionary().
func (s *Stream) SetDictionary(dictionary []byte) int {
	wrap := s.wrap
	if wrap == 2 || (wrap == 1 && s.status != initState) || s.lookahead != 0 {
		return StreamError
	}
	if wrap == 1 {
		s.Adler = adler32Update(s.Adler, dictionary)
	}
	s.wrap = 0

	if len(dictionary) >= s.wSize {
		if wrap == 0 {
			s.clearHash()
			s.strstart = 0
			s.blockStart = 0
			s.insert = 0
		}
		dictionary = dictionary[len(dictionary)-s.wSize:]
	}

	savedIn, savedPos := s.in, s.inPos
	s.in, s.inPos = dictionary, 0
	s.fillWindow()
	for s.lookahead >= minMatch {
		str := s.strstart
		n := s.lookahead - (minMatch - 1)
		for {
			s.insH = s.updateHash(s.insH, s.window[str+minMatch-1])
			s.prev[str&s.wMask] = s.head[s.insH]
			s.head[s.insH] = uint16(str)
			str++
			n--
			if n == 0 {
				break
			}
		}
		s.strstart = str
		s.lookahead = minMatch - 1
		s.fillWindow()
	}
	s.strstart += s.lookahead
	s.blockStart = s.strstart
	s.insert = s.lookahead
	s.lookahead = 0
	s.matchLength = minMatch - 1
	s.prevLength = minMatch - 1
	s.matchAvailable = false
	s.in, s.inPos = savedIn, savedPos
	s.wrap = wrap
	return OK
}

func (s *Stream) resetKeep() {
	s.TotalIn, s.TotalOut = 0, 0
	s.pending = 0
	s.pendingOut = 0
	if s.wrap < 0 {
		s.wrap = -s.wrap
	}
	if s.wrap == 2 {
		s.status = gzipState
		s.Adler = 0
	} else {
		s.status = initState
		s.Adler = 1
	}
	s.lastFlush = -2
	s.trInit()
}

func (s *Stream) lmInit() {
	s.windowSize = 2 * s.wSize
	s.clearHash()
	c := configurationTable[s.level]
	s.maxLazyMatch = c.maxLazy
	s.goodMatch = c.goodLength
	s.niceMatch = c.niceLength
	s.maxChainLength = c.maxChain

	s.strstart = 0
	s.blockStart = 0
	s.lookahead = 0
	s.insert = 0
	s.matchLength = minMatch - 1
	s.prevLength = minMatch - 1
	s.matchAvailable = false
	s.insH = 0
}

// Reset is deflateReset().
func (s *Stream) Reset() int {
	s.resetKeep()
	s.lmInit()
	return OK
}

// Params is deflateParams(). Any output it produces goes to the current
// output window, exactly as zlib's would.
func (s *Stream) Params(level, strategy int) int {
	if level == DefaultCompression {
		level = 6
	}
	if level < 0 || level > 9 || strategy < 0 || strategy > Fixed {
		return StreamError
	}
	fn := configurationTable[s.level].fn
	if (strategy != s.strategy || fn != configurationTable[level].fn) && s.lastFlush != -2 {
		err := s.Deflate(Block)
		if err == StreamError {
			return err
		}
		if s.AvailIn() != 0 || (s.strstart-s.blockStart)+s.lookahead != 0 {
			return BufError
		}
	}
	if s.level != level {
		if s.level == 0 && s.matches != 0 {
			if s.matches == 1 {
				s.slideHash()
			} else {
				s.clearHash()
			}
			s.matches = 0
		}
		s.level = level
		c := configurationTable[level]
		s.maxLazyMatch = c.maxLazy
		s.goodMatch = c.goodLength
		s.niceMatch = c.niceLength
		s.maxChainLength = c.maxChain
	}
	s.strategy = strategy
	return OK
}

func (s *Stream) putShortMSB(b uint32) {
	s.putByte(byte(b >> 8))
	s.putByte(byte(b))
}

func (s *Stream) flushPending() {
	s.trFlushBits()
	n := s.pending
	if avail := len(s.out) - s.outPos; n > avail {
		n = avail
	}
	if n == 0 {
		return
	}
	copy(s.out[s.outPos:s.outPos+n], s.pendingBuf[s.pendingOut:s.pendingOut+n])
	s.outPos += n
	s.pendingOut += n
	s.TotalOut += uint64(n)
	s.pending -= n
	if s.pending == 0 {
		s.pendingOut = 0
	}
}

// Deflate is deflate(strm, flush).
func (s *Stream) Deflate(flush int) int {
	if flush > Block || flush < 0 {
		return StreamError
	}
	if s.status == finishState && flush != Finish {
		return StreamError
	}
	if s.AvailOut() == 0 {
		return BufError
	}
	oldFlush := s.lastFlush
	s.lastFlush = flush

	if s.pending != 0 {
		s.flushPending()
		if s.AvailOut() == 0 {
			s.lastFlush = -1
			return OK
		}
	} else if s.AvailIn() == 0 && rank(flush) <= rank(oldFlush) && flush != Finish {
		return BufError
	}

	if s.status == finishState && s.AvailIn() != 0 {
		return BufError
	}

	if s.status == initState && s.wrap == 0 {
		s.status = busyState
	}
	if s.status == initState {
		header := uint32(zDeflated+((s.wBits-8)<<4)) << 8
		var levelFlags uint32
		switch {
		case s.strategy >= HuffmanOnly || s.level < 2:
			levelFlags = 0
		case s.level < 6:
			levelFlags = 1
		case s.level == 6:
			levelFlags = 2
		default:
			levelFlags = 3
		}
		header |= levelFlags << 6
		if s.strstart != 0 {
			header |= presetDict
		}
		header += 31 - (header % 31)
		s.putShortMSB(header)
		if s.strstart != 0 {
			s.putShortMSB(s.Adler >> 16)
			s.putShortMSB(s.Adler & 0xffff)
		}
		s.Adler = 1
		s.status = busyState
		s.flushPending()
		if s.pending != 0 {
			s.lastFlush = -1
			return OK
		}
	}
	if s.status == gzipState {
		s.Adler = 0
		s.putByte(31)
		s.putByte(139)
		s.putByte(8)
		s.putByte(0)
		s.putByte(0)
		s.putByte(0)
		s.putByte(0)
		s.putByte(0)
		switch {
		case s.level == 9:
			s.putByte(2)
		case s.strategy >= HuffmanOnly || s.level < 2:
			s.putByte(4)
		default:
			s.putByte(0)
		}
		s.putByte(s.OSCode)
		s.status = busyState
		s.flushPending()
		if s.pending != 0 {
			s.lastFlush = -1
			return OK
		}
	}

	if s.AvailIn() != 0 || s.lookahead != 0 || (flush != NoFlush && s.status != finishState) {
		var bstate blockState
		switch {
		case s.level == 0:
			bstate = s.deflateStored(flush)
		case s.strategy == HuffmanOnly:
			bstate = s.deflateHuff(flush)
		case s.strategy == RLE:
			bstate = s.deflateRle(flush)
		case configurationTable[s.level].fn == fnFast:
			bstate = s.deflateFast(flush)
		default:
			bstate = s.deflateSlow(flush)
		}

		if bstate == finishStarted || bstate == finishDone {
			s.status = finishState
		}
		if bstate == needMore || bstate == finishStarted {
			if s.AvailOut() == 0 {
				s.lastFlush = -1
			}
			return OK
		}
		if bstate == blockDone {
			if flush == PartialFlush {
				s.trAlign()
			} else if flush != Block {
				s.trStoredBlock(nil, 0, 0)
				if flush == FullFlush {
					s.clearHash()
					if s.lookahead == 0 {
						s.strstart = 0
						s.blockStart = 0
						s.insert = 0
					}
				}
			}
			s.flushPending()
			if s.AvailOut() == 0 {
				s.lastFlush = -1
				return OK
			}
		}
	}

	if flush != Finish {
		return OK
	}
	if s.wrap <= 0 {
		return StreamEnd
	}

	if s.wrap == 2 {
		s.putByte(byte(s.Adler))
		s.putByte(byte(s.Adler >> 8))
		s.putByte(byte(s.Adler >> 16))
		s.putByte(byte(s.Adler >> 24))
		s.putByte(byte(s.TotalIn))
		s.putByte(byte(s.TotalIn >> 8))
		s.putByte(byte(s.TotalIn >> 16))
		s.putByte(byte(s.TotalIn >> 24))
	} else {
		s.putShortMSB(s.Adler >> 16)
		s.putShortMSB(s.Adler & 0xffff)
	}
	s.flushPending()
	if s.wrap > 0 {
		s.wrap = -s.wrap
	}
	if s.pending != 0 {
		return OK
	}
	return StreamEnd
}

// longestMatch is zlib's (non-UNALIGNED_OK) longest_match. Like zlib it
// never compares byte 2 of a candidate (the hash guarantees it) and
// compares up to MAX_MATCH bytes regardless of lookahead, clamping after.
func (s *Stream) longestMatch(curMatch int) int {
	chainLength := s.maxChainLength
	win := s.window
	scan := s.strstart
	bestLen := s.prevLength
	niceMatch := s.niceMatch
	limit := 0
	if s.strstart > s.maxDist() {
		limit = s.strstart - s.maxDist()
	}
	prev := s.prev
	wmask := s.wMask

	scanEnd1 := win[scan+bestLen-1]
	scanEnd := win[scan+bestLen]
	scan0, scan1 := win[scan], win[scan+1]

	if s.prevLength >= s.goodMatch {
		chainLength >>= 2
	}
	if niceMatch > s.lookahead {
		niceMatch = s.lookahead
	}
	sw := win[scan : scan+maxMatch]

	for {
		match := curMatch
		if win[match+bestLen] == scanEnd && win[match+bestLen-1] == scanEnd1 &&
			win[match] == scan0 && win[match+1] == scan1 {
			mw := win[match : match+maxMatch]
			n := 3
			for n+8 <= maxMatch {
				x := binary.LittleEndian.Uint64(sw[n:]) ^ binary.LittleEndian.Uint64(mw[n:])
				if x != 0 {
					n += bits.TrailingZeros64(x) >> 3
					goto done
				}
				n += 8
			}
			for n < maxMatch && sw[n] == mw[n] {
				n++
			}
		done:
			if n > bestLen {
				s.matchStart = curMatch
				bestLen = n
				if n >= niceMatch {
					break
				}
				scanEnd1 = win[scan+bestLen-1]
				scanEnd = win[scan+bestLen]
			}
		}
		curMatch = int(prev[curMatch&wmask])
		if curMatch <= limit {
			break
		}
		chainLength--
		if chainLength == 0 {
			break
		}
	}
	if bestLen <= s.lookahead {
		return bestLen
	}
	return s.lookahead
}

// flushBlockOnly is FLUSH_BLOCK_ONLY.
func (s *Stream) flushBlockOnly(last int) {
	var buf []byte
	if s.blockStart >= 0 {
		buf = s.window[s.blockStart:]
	}
	s.trFlushBlock(buf, s.strstart-s.blockStart, last)
	s.blockStart = s.strstart
	s.flushPending()
}

func (s *Stream) deflateStored(flush int) blockState {
	minBlock := s.pendingBufSize - 5
	if minBlock > s.wSize {
		minBlock = s.wSize
	}
	var length, left, have, last int
	used := s.AvailIn()
	for {
		length = maxStored
		have = (s.biValid + 42) >> 3
		if s.AvailOut() < have {
			break
		}
		have = s.AvailOut() - have
		left = s.strstart - s.blockStart
		if length > left+s.AvailIn() {
			length = left + s.AvailIn()
		}
		if length > have {
			length = have
		}
		if length < minBlock && ((length == 0 && flush != Finish) || flush == NoFlush ||
			length != left+s.AvailIn()) {
			break
		}
		last = 0
		if flush == Finish && length == left+s.AvailIn() {
			last = 1
		}
		s.trStoredBlock(nil, 0, last)
		s.pendingBuf[s.pending-4] = byte(length)
		s.pendingBuf[s.pending-3] = byte(length >> 8)
		s.pendingBuf[s.pending-2] = ^byte(length)
		s.pendingBuf[s.pending-1] = ^byte(length >> 8)
		s.flushPending()

		if left != 0 {
			if left > length {
				left = length
			}
			copy(s.out[s.outPos:s.outPos+left], s.window[s.blockStart:s.blockStart+left])
			s.outPos += left
			s.TotalOut += uint64(left)
			s.blockStart += left
			length -= left
		}
		if length != 0 {
			s.readBuf(s.out[s.outPos:s.outPos+length], length)
			s.outPos += length
			s.TotalOut += uint64(length)
		}
		if last != 0 {
			break
		}
	}

	used -= s.AvailIn()
	if used != 0 {
		if used >= s.wSize {
			s.matches = 2
			copy(s.window[:s.wSize], s.in[s.inPos-s.wSize:s.inPos])
			s.strstart = s.wSize
			s.insert = s.strstart
		} else {
			if s.windowSize-s.strstart <= used {
				s.strstart -= s.wSize
				copy(s.window[:s.strstart], s.window[s.wSize:s.wSize+s.strstart])
				if s.matches < 2 {
					s.matches++
				}
				if s.insert > s.strstart {
					s.insert = s.strstart
				}
			}
			copy(s.window[s.strstart:s.strstart+used], s.in[s.inPos-used:s.inPos])
			s.strstart += used
			s.insert += min(used, s.wSize-s.insert)
		}
		s.blockStart = s.strstart
	}
	if s.highWater < s.strstart {
		s.highWater = s.strstart
	}

	if last != 0 {
		return finishDone
	}

	if flush != NoFlush && flush != Finish && s.AvailIn() == 0 && s.strstart == s.blockStart {
		return blockDone
	}

	have = s.windowSize - s.strstart
	if s.AvailIn() > have && s.blockStart >= s.wSize {
		s.blockStart -= s.wSize
		s.strstart -= s.wSize
		copy(s.window[:s.strstart], s.window[s.wSize:s.wSize+s.strstart])
		if s.matches < 2 {
			s.matches++
		}
		have += s.wSize
		if s.insert > s.strstart {
			s.insert = s.strstart
		}
	}
	if have > s.AvailIn() {
		have = s.AvailIn()
	}
	if have != 0 {
		s.readBuf(s.window[s.strstart:s.strstart+have], have)
		s.strstart += have
		s.insert += min(have, s.wSize-s.insert)
	}
	if s.highWater < s.strstart {
		s.highWater = s.strstart
	}

	have = (s.biValid + 42) >> 3
	have = min(s.pendingBufSize-have, maxStored)
	minBlock = min(have, s.wSize)
	left = s.strstart - s.blockStart
	if left >= minBlock ||
		((left != 0 || flush == Finish) && flush != NoFlush && s.AvailIn() == 0 && left <= have) {
		length = min(left, have)
		last = 0
		if flush == Finish && s.AvailIn() == 0 && length == left {
			last = 1
		}
		s.trStoredBlock(s.window[s.blockStart:], length, last)
		s.blockStart += length
		s.flushPending()
	}
	if last != 0 {
		return finishStarted
	}
	return needMore
}

func (s *Stream) deflateFast(flush int) blockState {
	for {
		if s.lookahead < minLookahead {
			s.fillWindow()
			if s.lookahead < minLookahead && flush == NoFlush {
				return needMore
			}
			if s.lookahead == 0 {
				break
			}
		}

		hashHead := 0
		if s.lookahead >= minMatch {
			hashHead = s.insertString(s.strstart)
		}
		if hashHead != 0 && uint32(s.strstart-hashHead) <= uint32(s.maxDist()) {
			s.matchLength = s.longestMatch(hashHead)
		}
		var bflush bool
		if s.matchLength >= minMatch {
			bflush = s.tallyDist(s.strstart-s.matchStart, s.matchLength-minMatch)
			s.lookahead -= s.matchLength
			if s.matchLength <= s.maxLazyMatch && s.lookahead >= minMatch {
				s.matchLength--
				for {
					s.strstart++
					s.insertString(s.strstart)
					s.matchLength--
					if s.matchLength == 0 {
						break
					}
				}
				s.strstart++
			} else {
				s.strstart += s.matchLength
				s.matchLength = 0
				s.insH = uint32(s.window[s.strstart])
				s.insH = s.updateHash(s.insH, s.window[s.strstart+1])
			}
		} else {
			bflush = s.tallyLit(s.window[s.strstart])
			s.lookahead--
			s.strstart++
		}
		if bflush {
			s.flushBlockOnly(0)
			if s.AvailOut() == 0 {
				return needMore
			}
		}
	}
	return s.finishBlock(flush, min(s.strstart, minMatch-1))
}

// finishBlock is the shared tail of deflate_fast/slow/rle/huff.
func (s *Stream) finishBlock(flush int, insert int) blockState {
	s.insert = insert
	if flush == Finish {
		s.flushBlockOnly(1)
		if s.AvailOut() == 0 {
			return finishStarted
		}
		return finishDone
	}
	if s.symNext != 0 {
		s.flushBlockOnly(0)
		if s.AvailOut() == 0 {
			return needMore
		}
	}
	return blockDone
}

func (s *Stream) deflateSlow(flush int) blockState {
	for {
		if s.lookahead < minLookahead {
			s.fillWindow()
			if s.lookahead < minLookahead && flush == NoFlush {
				return needMore
			}
			if s.lookahead == 0 {
				break
			}
		}

		hashHead := 0
		if s.lookahead >= minMatch {
			hashHead = s.insertString(s.strstart)
		}

		s.prevLength = s.matchLength
		s.prevMatch = s.matchStart
		s.matchLength = minMatch - 1

		if hashHead != 0 && s.prevLength < s.maxLazyMatch &&
			uint32(s.strstart-hashHead) <= uint32(s.maxDist()) {
			s.matchLength = s.longestMatch(hashHead)
			if s.matchLength <= 5 && (s.strategy == Filtered ||
				(s.matchLength == minMatch && s.strstart-s.matchStart > tooFar)) {
				s.matchLength = minMatch - 1
			}
		}

		if s.prevLength >= minMatch && s.matchLength <= s.prevLength {
			maxInsert := s.strstart + s.lookahead - minMatch
			bflush := s.tallyDist(s.strstart-1-s.prevMatch, s.prevLength-minMatch)
			s.lookahead -= s.prevLength - 1
			s.prevLength -= 2
			for {
				s.strstart++
				if s.strstart <= maxInsert {
					s.insertString(s.strstart)
				}
				s.prevLength--
				if s.prevLength == 0 {
					break
				}
			}
			s.matchAvailable = false
			s.matchLength = minMatch - 1
			s.strstart++
			if bflush {
				s.flushBlockOnly(0)
				if s.AvailOut() == 0 {
					return needMore
				}
			}
		} else if s.matchAvailable {
			if s.tallyLit(s.window[s.strstart-1]) {
				s.flushBlockOnly(0)
			}
			s.strstart++
			s.lookahead--
			if s.AvailOut() == 0 {
				return needMore
			}
		} else {
			s.matchAvailable = true
			s.strstart++
			s.lookahead--
		}
	}
	if s.matchAvailable {
		s.tallyLit(s.window[s.strstart-1])
		s.matchAvailable = false
	}
	return s.finishBlock(flush, min(s.strstart, minMatch-1))
}

func (s *Stream) deflateRle(flush int) blockState {
	for {
		if s.lookahead <= maxMatch {
			s.fillWindow()
			if s.lookahead <= maxMatch && flush == NoFlush {
				return needMore
			}
			if s.lookahead == 0 {
				break
			}
		}

		s.matchLength = 0
		if s.lookahead >= minMatch && s.strstart > 0 {
			win := s.window
			scan := s.strstart - 1
			prev := win[scan]
			if prev == win[scan+1] && prev == win[scan+2] && prev == win[scan+3] {
				// zlib scans from strstart+2 (in groups of 8, the last
				// group reaching strstart+MAX_MATCH) for the first
				// mismatch; the result is capped at MAX_MATCH.
				strend := s.strstart + maxMatch
				p := scan + 3
				for {
					p++
					if p >= strend || win[p] != prev {
						break
					}
				}
				if p > strend {
					p = strend
				}
				s.matchLength = maxMatch - (strend - p)
				if s.matchLength > s.lookahead {
					s.matchLength = s.lookahead
				}
			}
		}

		var bflush bool
		if s.matchLength >= minMatch {
			bflush = s.tallyDist(1, s.matchLength-minMatch)
			s.lookahead -= s.matchLength
			s.strstart += s.matchLength
			s.matchLength = 0
		} else {
			bflush = s.tallyLit(s.window[s.strstart])
			s.lookahead--
			s.strstart++
		}
		if bflush {
			s.flushBlockOnly(0)
			if s.AvailOut() == 0 {
				return needMore
			}
		}
	}
	return s.finishBlock(flush, 0)
}

func (s *Stream) deflateHuff(flush int) blockState {
	for {
		if s.lookahead == 0 {
			s.fillWindow()
			if s.lookahead == 0 {
				if flush == NoFlush {
					return needMore
				}
				break
			}
		}
		s.matchLength = 0
		bflush := s.tallyLit(s.window[s.strstart])
		s.lookahead--
		s.strstart++
		if bflush {
			s.flushBlockOnly(0)
			if s.AvailOut() == 0 {
				return needMore
			}
		}
	}
	return s.finishBlock(flush, 0)
}

func adler32Update(adler uint32, p []byte) uint32 {
	const mod = 65521
	const nmax = 5552
	s1, s2 := adler&0xffff, adler>>16
	for len(p) > 0 {
		n := len(p)
		if n > nmax {
			n = nmax
		}
		for _, b := range p[:n] {
			s1 += uint32(b)
			s2 += s1
		}
		s1 %= mod
		s2 %= mod
		p = p[n:]
	}
	return s2<<16 | s1
}
