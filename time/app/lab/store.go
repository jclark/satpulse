package lab

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"hash/crc32"
	"io"
	"sync"
	"time"
)

const (
	// blockSize is the size of the records of a block before compression. It is
	// twice the distance that deflate looks back, so that the cost of starting
	// each block with no history is small.
	blockSize       = 64 << 10
	streamClientBuf = 2048
)

// gzipHeader is a gzip member header with no optional fields and no modification time.
var gzipHeader = []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff}

// deflateFinal is an empty final deflate block, which ends a deflate stream
// that is at a byte boundary.
var deflateFinal = []byte{0x03, 0x00}

// block is a block's worth of records, compressed once and never changed. The
// same compressed bytes go to the file, stay in memory as history, and go to
// HTTP clients.
type block struct {
	// data is a deflate stream that was compressed with no history and ends
	// with a sync flush, so that it ends at a byte boundary and has no final
	// block. Blocks can therefore be joined into one deflate stream, and a
	// block followed by deflateFinal is a complete deflate stream.
	data []byte
	crc  uint32 // CRC-32 of the records
	size int    // size of the records
	end  time.Time
}

func newBlock(records []byte, end time.Time) *block {
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		panic(err)
	}
	// A bytes.Buffer never fails to write.
	fw.Write(records)
	fw.Flush()
	return &block{
		data: buf.Bytes(),
		crc:  crc32.ChecksumIEEE(records),
		size: len(records),
		end:  end,
	}
}

// member returns the block as a gzip member.
func (b *block) member() []byte {
	m := make([]byte, 0, len(gzipHeader)+len(b.data)+len(deflateFinal)+8)
	m = append(m, gzipHeader...)
	m = append(m, b.data...)
	m = append(m, deflateFinal...)
	return appendGzipTrailer(m, b.crc, uint32(b.size))
}

// inflate writes the records of the block to w.
func (b *block) inflate(w io.Writer) error {
	fr := flate.NewReader(io.MultiReader(bytes.NewReader(b.data), bytes.NewReader(deflateFinal)))
	_, err := io.Copy(w, fr)
	return err
}

func appendGzipTrailer(b []byte, crc, size uint32) []byte {
	b = binary.LittleEndian.AppendUint32(b, crc)
	return binary.LittleEndian.AppendUint32(b, size)
}

// recordStore collects the lines of the record stream into blocks. It keeps
// the completed blocks of the last while as history for HTTP clients, and
// passes each line on to the connected clients without blocking.
type recordStore struct {
	blockSize int
	history   time.Duration

	mu      sync.Mutex
	closed  bool
	blocks  []*block // completed blocks that are not older than history
	open    []byte   // records of the block being filled
	clients map[chan []byte]struct{}
}

func newRecordStore(blockSize int, history time.Duration) *recordStore {
	return &recordStore{
		blockSize: blockSize,
		history:   history,
		open:      make([]byte, 0, blockSize+1024),
		clients:   make(map[chan []byte]struct{}),
	}
}

// add adds a line to the stream at time now. If that completes a block, add
// returns the block, to be written to the file.
func (s *recordStore) add(line []byte, now time.Time) *block {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = append(s.open, line...)
	for ch := range s.clients {
		select {
		case ch <- line:
		default:
			// Slow client fell behind; disconnect it so that adding never blocks.
			delete(s.clients, ch)
			close(ch)
		}
	}
	if len(s.open) < s.blockSize {
		return nil
	}
	return s.completeBlock(now)
}

// finish completes the block being filled, at the end of the run. It returns
// nil if the block has no records.
func (s *recordStore) finish(now time.Time) *block {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.open) == 0 {
		return nil
	}
	return s.completeBlock(now)
}

func (s *recordStore) completeBlock(now time.Time) *block {
	b := newBlock(s.open, now)
	s.open = s.open[:0]
	n := 0
	for n < len(s.blocks) && now.Sub(s.blocks[n].end) > s.history {
		n++
	}
	s.blocks = s.blocks[n:]
	if s.history > 0 {
		s.blocks = append(s.blocks, b)
	}
	return b
}

// subscribe returns the history and a channel that gets every line added from
// now on, with nothing missed and nothing repeated between the two. The
// history is the completed blocks that are not older than maxAge at time now,
// then the records of the block being filled; a negative maxAge means all the
// history there is, and zero means none. A maxAge is honoured to the nearest
// block.
func (s *recordStore) subscribe(maxAge time.Duration, now time.Time) (blocks []*block, open []byte, ch <-chan []byte, unsub func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxAge != 0 && s.history > 0 {
		n := 0
		for maxAge > 0 && n < len(s.blocks) && now.Sub(s.blocks[n].end) > maxAge {
			n++
		}
		blocks = append(blocks, s.blocks[n:]...)
		open = bytes.Clone(s.open)
	}
	c := make(chan []byte, streamClientBuf)
	if s.closed {
		close(c)
		return blocks, open, c, func() {}
	}
	s.clients[c] = struct{}{}
	return blocks, open, c, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.clients[c]; ok {
			delete(s.clients, c)
			close(c)
		}
	}
}

func (s *recordStore) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for ch := range s.clients {
		delete(s.clients, ch)
		close(ch)
	}
}

// stats returns the number of connected clients, and the number of completed
// blocks held as history with their total compressed size.
func (s *recordStore) stats() (clients, blocks, size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.blocks {
		size += len(b.data)
	}
	return len(s.clients), len(s.blocks), size
}

// crc32Combine returns the CRC-32 of two sequences of bytes joined, given the
// CRC-32 of each and the length of the second. This is the algorithm of
// crc32_combine in zlib: applying the CRC of len2 zero bytes to crc1 is done
// with a matrix over GF(2) that is squared for each bit of len2.
func crc32Combine(crc1, crc2 uint32, len2 int) uint32 {
	if len2 <= 0 {
		return crc1
	}
	var even, odd [32]uint32
	// odd is the operator for one zero bit.
	odd[0] = crc32.IEEE
	row := uint32(1)
	for n := 1; n < 32; n++ {
		odd[n] = row
		row <<= 1
	}
	gf2MatrixSquare(&even, &odd)
	gf2MatrixSquare(&odd, &even)
	// odd is now the operator for four zero bits; the first squaring below
	// gives the operator for one zero byte.
	for {
		gf2MatrixSquare(&even, &odd)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&even, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}
		gf2MatrixSquare(&odd, &even)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&odd, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}
	}
	return crc1 ^ crc2
}

func gf2MatrixTimes(mat *[32]uint32, vec uint32) uint32 {
	var sum uint32
	for i := 0; vec != 0; i, vec = i+1, vec>>1 {
		if vec&1 != 0 {
			sum ^= mat[i]
		}
	}
	return sum
}

func gf2MatrixSquare(square, mat *[32]uint32) {
	for n := range 32 {
		square[n] = gf2MatrixTimes(mat, mat[n])
	}
}
