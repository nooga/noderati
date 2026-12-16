package zlibdeflate

// NodeHandle reproduces how Node drives zlib's compressor: the same
// deflateInit2 parameters (src/node_zlib.cc) and the same sequence of
// deflate() calls with the same output-buffer sizes lib/zlib.js hands it.
// The buffer sizes matter because zlib's output depends on avail_out
// (stored blocks are cut to fit it, and flush markers are emitted only
// when there is room), so matching Node byte for byte means replaying its
// chunkSize/_outOffset bookkeeping.

// Mode is which of Node's compressing zlib classes a handle backs.
type Mode int

const (
	ModeDeflate Mode = iota // zlib wrapper
	ModeGzip                // gzip wrapper
	ModeRaw                 // DeflateRaw
)

// DefaultChunkSize is zlib.constants.Z_DEFAULT_CHUNK.
const DefaultChunkSize = 16 * 1024

// Error is a failure Node would report from its zlib binding.
type Error struct {
	Message string
	Code    int // zlib return code (Z_STREAM_ERROR, Z_BUF_ERROR, ...)
}

func (e *Error) Error() string { return e.Message }

// NodeHandle is one Deflate/Gzip/DeflateRaw instance's native handle.
type NodeHandle struct {
	z         *Stream
	mode      Mode
	dict      []byte
	chunkSize int
	// outOffset is lib/zlib.js's this._outOffset: how far into the current
	// chunkSize output buffer the stream has written. Only the stream
	// (async) path advances it.
	outOffset int
	// lastAvailOut is strm.avail_out as the last deflate() call left it;
	// deflateParams() writes into that stale space in Node.
	lastAvailOut int
}

// NewNodeHandle is `new zlib.Deflate/Gzip/DeflateRaw(opts)` after
// lib/zlib.js has validated the options: windowBits is 8..15 (DeflateRaw
// already maps 8 to 9), dictionary is ignored for Gzip as in Node.
func NewNodeHandle(mode Mode, level, windowBits, memLevel, strategy, chunkSize int, dictionary []byte, osCode byte) (*NodeHandle, error) {
	wb := windowBits
	switch mode {
	case ModeGzip:
		wb += 16
		dictionary = nil
	case ModeRaw:
		wb = -wb
	}
	z, rc := NewStream(level, wb, memLevel, strategy)
	if rc != OK {
		return nil, &Error{"Initialization failed", rc}
	}
	z.OSCode = osCode
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	h := &NodeHandle{z: z, mode: mode, dict: dictionary, chunkSize: chunkSize}
	if err := h.setDictionary(); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *NodeHandle) setDictionary() error {
	if h.dict == nil {
		return nil
	}
	if rc := h.z.SetDictionary(h.dict); rc != OK {
		return &Error{"Failed to set dictionary", rc}
	}
	return nil
}

// Write is one handle.write()/writeSync() of chunk with the given flush
// flag, run to completion the way lib/zlib.js runs it: deflate() into
// whatever room is left in the current chunkSize output buffer, then into
// fresh chunkSize buffers for as long as deflate() fills them. streaming
// selects lib/zlib.js's stream path (processChunk/processCallback, which
// carries the output buffer offset across writes) over its one-shot sync
// path (processChunkSync). It returns all output of the write.
func (h *NodeHandle) Write(chunk []byte, flush int, streaming bool) ([]byte, error) {
	z := h.z
	z.SetInput(chunk)
	availOutBefore := h.chunkSize - h.outOffset
	var res []byte
	for {
		n := len(res)
		if cap(res)-n < availOutBefore {
			grown := make([]byte, n, n+availOutBefore+n/2)
			copy(grown, res)
			res = grown
		}
		z.SetOutput(res[n : n+availOutBefore])
		rc := z.Deflate(flush)
		have := z.Written()
		res = res[:n+have]
		availOutAfter := z.AvailOut()
		h.lastAvailOut = availOutAfter
		// node_zlib.cc's error check for a deflate() result.
		switch rc {
		case OK, BufError:
			if availOutAfter != 0 && flush == Finish {
				return nil, &Error{"unexpected end of file", BufError}
			}
		case StreamEnd:
		default:
			return nil, &Error{"Zlib error", rc}
		}
		if streaming {
			h.outOffset += have
		}
		if availOutAfter == 0 || h.outOffset >= h.chunkSize {
			availOutBefore = h.chunkSize
			if streaming {
				h.outOffset = 0
			}
		}
		if availOutAfter != 0 {
			return res, nil
		}
	}
}

// Params is the handle's params(level, strategy) (ZlibContext::SetParams):
// deflateParams() on Deflate and DeflateRaw, nothing on Gzip. lib/zlib.js
// has already sync-flushed. Whatever deflateParams() itself emits lands in
// the stale remainder of the previous output buffer, which JS never reads,
// so it is dropped here too.
func (h *NodeHandle) Params(level, strategy int) error {
	if h.mode == ModeGzip {
		return nil
	}
	h.z.SetOutput(make([]byte, h.lastAvailOut))
	rc := h.z.Params(level, strategy)
	h.lastAvailOut = h.z.AvailOut()
	if rc != OK && rc != BufError {
		return &Error{"Failed to set parameters", rc}
	}
	return nil
}

// Reset is the handle's reset(): deflateReset() plus the dictionary again.
func (h *NodeHandle) Reset() error {
	h.z.Reset()
	return h.setDictionary()
}
