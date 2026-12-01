//go:build ee

package delta

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync/atomic"
)

const (
	// MinBlock is the smallest block, and the one files up to 1 GiB use.
	MinBlock = 16 << 10
	// MaxBlocks bounds a signature: the block size doubles until the file
	// fits in this many.
	MaxBlocks = 65536
	// Large is the size from which the follower asks for a delta.
	Large = 1 << 20
	// StrongLen is how much of a block's SHA-256 the signature keeps.
	StrongLen = 16
	// MaxLiteral bounds one literal op.
	MaxLiteral = 1 << 20
	// MaxBlockSize bounds a block, so a hostile signature cannot make Diff
	// allocate more than 2*MaxBlockSize. BlockSize reaches it only for files
	// beyond MaxBlocks*MaxBlockSize (1 TiB), which Sign then refuses.
	MaxBlockSize = 16 << 20
)

const (
	opCopy    = 0x01
	opLiteral = 0x02
)

// ErrCorrupt is a signature or an ops stream that is malformed, out of
// bounds or cut short.
var ErrCorrupt = errors.New("delta: corrupt delta or signature")

// ErrTooLarge is a file that does not fit MaxBlocks blocks of the given size.
var ErrTooLarge = errors.New("delta: file has too many blocks")

// BlockSize is the block size for a file of the given size: MinBlock,
// doubled until ceil(size/block) <= MaxBlocks (capped at MaxBlockSize).
func BlockSize(size int64) int {
	b := int64(MinBlock)
	for b < MaxBlockSize && size > b*MaxBlocks {
		b <<= 1
	}
	return int(b)
}

func validBlock(b int) bool { return b >= MinBlock && b <= MaxBlockSize }

// Signature is what a holder of the old file sends: per block a weak rolling
// sum and the head of the SHA-256. The last block may be short.
type Signature struct {
	Block  int
	Weak   []uint32
	Strong [][StrongLen]byte
}

func (s Signature) valid() bool {
	return validBlock(s.Block) && len(s.Weak) == len(s.Strong) && len(s.Weak) <= MaxBlocks
}

// plausible is the wire check on top of valid: a block larger than MinBlock
// exists only because the file would otherwise need more than MaxBlocks
// blocks, so BlockSize guarantees more than MaxBlocks/2 of them. A signature
// that claims fewer is not one a holder of the file can have made.
func plausible(block, n int) bool {
	return block == MinBlock || 2*n > MaxBlocks
}

// weakSum is rsync's rolling checksum over p: a is the sum of the bytes, b
// the sum of (len-i)*p[i], both mod 2^16, and weak = a | b<<16. Wrapping
// uint32 arithmetic is exact mod 2^16.
func weakSum(p []byte) uint32 {
	var a, b uint32
	n := uint32(len(p))
	for i, x := range p {
		a += uint32(x)
		b += (n - uint32(i)) * uint32(x)
	}
	return a&0xffff | (b&0xffff)<<16
}

// strongBytes counts every byte strongSum has hashed, process-wide. It exists
// so tests can hold Diff to its hashing budget by what was actually hashed.
var strongBytes atomic.Int64

// strongSum is the only place a strong sum is computed.
func strongSum(p []byte) (s [StrongLen]byte) {
	strongBytes.Add(int64(len(p)))
	h := sha256.Sum256(p)
	copy(s[:], h[:StrongLen])
	return s
}

// Sign reads r in blocks of the given size and returns its signature.
func Sign(r io.Reader, block int) (Signature, error) {
	if !validBlock(block) {
		return Signature{}, fmt.Errorf("delta: block size %d out of range", block)
	}
	sig := Signature{Block: block}
	buf := make([]byte, block)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if len(sig.Weak) == MaxBlocks {
				return Signature{}, ErrTooLarge
			}
			sig.Weak = append(sig.Weak, weakSum(buf[:n]))
			sig.Strong = append(sig.Strong, strongSum(buf[:n]))
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return sig, nil
		}
		if err != nil {
			return Signature{}, err
		}
	}
}

// MarshalBinary is uint32 block, uint32 n, then n x (uint32 weak, 16 bytes),
// big endian.
func (s Signature) MarshalBinary() ([]byte, error) {
	if !s.valid() || !plausible(s.Block, len(s.Weak)) {
		return nil, fmt.Errorf("delta: signature out of range")
	}
	n := len(s.Weak)
	b := make([]byte, 0, 8+n*(4+StrongLen))
	b = binary.BigEndian.AppendUint32(b, uint32(s.Block))
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	for i := 0; i < n; i++ {
		b = binary.BigEndian.AppendUint32(b, s.Weak[i])
		b = append(b, s.Strong[i][:]...)
	}
	return b, nil
}

// UnmarshalBinary parses MarshalBinary's form. The block size and the count
// are checked, and the exact length, before anything is allocated.
func (s *Signature) UnmarshalBinary(b []byte) error {
	if len(b) < 8 {
		return ErrCorrupt
	}
	block := binary.BigEndian.Uint32(b)
	n := binary.BigEndian.Uint32(b[4:])
	if block < MinBlock || block > MaxBlockSize || n > MaxBlocks || !plausible(int(block), int(n)) {
		return ErrCorrupt
	}
	if int64(len(b)) != 8+int64(n)*(4+StrongLen) {
		return ErrCorrupt
	}
	out := Signature{
		Block:  int(block),
		Weak:   make([]uint32, n),
		Strong: make([][StrongLen]byte, n),
	}
	b = b[8:]
	for i := range out.Weak {
		out.Weak[i] = binary.BigEndian.Uint32(b)
		copy(out.Strong[i][:], b[4:4+StrongLen])
		b = b[4+StrongLen:]
	}
	*s = out
	return nil
}

type strongKey struct {
	weak   uint32
	strong [StrongLen]byte
}

// opWriter writes ops through a buffer and counts what it wrote.
type opWriter struct {
	w   *bufio.Writer
	n   int64
	lit []byte
	tmp [binary.MaxVarintLen64 + 1]byte
}

func (o *opWriter) write(p []byte) error {
	n, err := o.w.Write(p)
	o.n += int64(n)
	return err
}

func (o *opWriter) flushLiteral() error {
	if len(o.lit) == 0 {
		return nil
	}
	o.tmp[0] = opLiteral
	k := binary.PutUvarint(o.tmp[1:], uint64(len(o.lit)))
	if err := o.write(o.tmp[:1+k]); err != nil {
		return err
	}
	err := o.write(o.lit)
	o.lit = o.lit[:0]
	return err
}

func (o *opWriter) addLiteral(p []byte) error {
	for len(p) > 0 {
		room := MaxLiteral - len(o.lit)
		take := len(p)
		if take > room {
			take = room
		}
		o.lit = append(o.lit, p[:take]...)
		p = p[take:]
		if len(o.lit) == MaxLiteral {
			if err := o.flushLiteral(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (o *opWriter) copyBlock(idx int) error {
	if err := o.flushLiteral(); err != nil {
		return err
	}
	o.tmp[0] = opCopy
	k := binary.PutUvarint(o.tmp[1:], uint64(idx))
	return o.write(o.tmp[:1+k])
}

// srcWindow is a sliding window over src that hashes everything it reads.
type srcWindow struct {
	r        io.Reader
	h        hash.Hash
	buf      []byte
	pos, end int
	eof      bool
}

// ensure reads until n bytes are available from pos, or src ends.
func (s *srcWindow) ensure(n int) error {
	empty := 0
	for s.end-s.pos < n && !s.eof {
		if s.end == len(s.buf) {
			s.end = copy(s.buf, s.buf[s.pos:s.end])
			s.pos = 0
		}
		k, err := s.r.Read(s.buf[s.end:])
		if k > 0 {
			s.h.Write(s.buf[s.end : s.end+k])
			s.end += k
			empty = 0
		} else if err == nil {
			if empty++; empty >= 100 {
				return io.ErrNoProgress
			}
		}
		if err == io.EOF {
			s.eof = true
		} else if err != nil {
			return err
		}
	}
	return nil
}

// creditPerByte is the strong-check budget each source byte earns, in bytes
// of hashing. A weak hit that the strong sum rejects costs a whole block, and
// rsync's weak sum maps constant runs to 0 (any byte value at large blocks),
// so without a budget a hostile signature, or honest data like a zero block
// against a run of spaces, would hash a block per source byte. With it the
// total hashing stays within creditPerByte*|src| + 3 blocks; a hit the budget
// cannot pay for counts as a miss, so output stays correct and only some
// matches are missed. A window that is byte for byte the constant window a
// strong check just rejected is skipped without being charged (see runLen),
// so a long constant run cannot starve the budget for what follows it.
const creditPerByte = 4

// Diff streams src against sig and writes the ops that rebuild src from the
// file sig was made of. sum is the SHA-256 of src as read; n is the number of
// ops bytes written to w.
func Diff(sig Signature, src io.Reader, w io.Writer) (sum [32]byte, n int64, err error) {
	if !sig.valid() {
		return sum, 0, ErrCorrupt
	}
	block := sig.Block
	weaks := make(map[uint32]struct{}, len(sig.Weak))
	index := make(map[strongKey]int, len(sig.Weak))
	for i := range sig.Weak {
		weaks[sig.Weak[i]] = struct{}{}
		k := strongKey{sig.Weak[i], sig.Strong[i]}
		if _, dup := index[k]; !dup {
			index[k] = i
		}
	}

	sw := &srcWindow{r: src, h: sha256.New(), buf: make([]byte, 2*block)}
	ow := &opWriter{w: bufio.NewWriterSize(w, 64<<10), lit: make([]byte, 0, 4096)}
	defer func() {
		if err == nil {
			err = ow.flushLiteral()
		}
		if err == nil {
			err = ow.w.Flush()
		}
		n = ow.n
		if err == nil {
			sw.h.Sum(sum[:0])
		}
	}()

	var a, b uint32
	haveWeak := false
	credit := 2 * int64(block)
	// runLen is the length of the run of equal bytes at the end of the
	// window (capped at block); the window is constant when it reaches block.
	// rejected is the byte of the constant window a strong check last
	// rejected, or -1: the next window, if it is the same constant, is the
	// same bytes and gets the same answer.
	runLen, rejected := 0, -1
	for {
		if err = sw.ensure(block); err != nil {
			return sum, 0, err
		}
		avail := sw.end - sw.pos
		if avail == 0 {
			return sum, 0, nil
		}
		if avail < block {
			// The tail. The basis' last block may be short: try it, and only
			// it, against the tail.
			tail := sw.buf[sw.pos:sw.end]
			if last := len(sig.Weak) - 1; last >= 0 && weakSum(tail) == sig.Weak[last] && strongSum(tail) == sig.Strong[last] {
				err = ow.copyBlock(last)
			} else {
				err = ow.addLiteral(tail)
			}
			return sum, 0, err
		}
		win := sw.buf[sw.pos : sw.pos+block]
		if !haveWeak {
			wk := weakSum(win)
			a, b = wk&0xffff, wk>>16
			haveWeak = true
			runLen = 1
			for runLen < block && win[block-1-runLen] == win[block-1] {
				runLen++
			}
			rejected = -1
		}
		wk := a | b<<16
		constant := runLen >= block
		if !constant {
			rejected = -1
		}
		if _, ok := weaks[wk]; ok && !(constant && rejected == int(win[0])) && credit >= int64(block) {
			credit -= int64(block)
			if idx, ok := index[strongKey{wk, strongSum(win)}]; ok {
				if err = ow.copyBlock(idx); err != nil {
					return sum, 0, err
				}
				sw.pos += block
				credit += creditPerByte * int64(block)
				haveWeak = false
				continue
			}
			if constant {
				rejected = int(win[0])
			}
		}
		credit += creditPerByte
		// No match: the first byte becomes literal and the window slides.
		out, lastByte := uint32(win[0]), win[block-1] // win may move when the buffer compacts
		if err = ow.addLiteral(win[:1]); err != nil {
			return sum, 0, err
		}
		if err = sw.ensure(block + 1); err != nil {
			return sum, 0, err
		}
		if sw.end-sw.pos < block+1 {
			// src ends with this window: what is left is a tail.
			sw.pos++
			haveWeak = false
			continue
		}
		in := uint32(sw.buf[sw.pos+block])
		if byte(in) == lastByte {
			if runLen < block {
				runLen++
			}
		} else {
			runLen = 1
		}
		a = (a - out + in) & 0xffff
		b = (b - uint32(block)*out + a) & 0xffff
		sw.pos++
	}
}

// readOpErr maps a read failure inside an op: a stream that ends is corrupt,
// any other failure is the reader's own.
func readOpErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrCorrupt
	}
	return err
}

// readUvarint is binary.ReadUvarint with its overflow reported as ErrCorrupt.
func readUvarint(r io.ByteReader) (uint64, error) {
	var x uint64
	for i := 0; i < binary.MaxVarintLen64; i++ {
		c, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		if c < 0x80 {
			if i == binary.MaxVarintLen64-1 && c > 1 {
				return 0, ErrCorrupt
			}
			return x | uint64(c)<<(7*uint(i)), nil
		}
		x |= uint64(c&0x7f) << (7 * uint(i))
	}
	return 0, ErrCorrupt
}

// Patch rebuilds a file from basis (basisSize bytes, signed with
// BlockSize(basisSize)) and ops, writing it to w. sum is the SHA-256 and n the
// length of what it wrote. Malformed ops are ErrCorrupt. The ops are not
// bounded in what they write; bound w.
func Patch(basis io.ReaderAt, basisSize int64, ops io.Reader, w io.Writer) (sum [32]byte, n int64, err error) {
	if basisSize < 0 {
		return sum, 0, ErrCorrupt
	}
	block := int64(BlockSize(basisSize))
	blocks := uint64((basisSize + block - 1) / block)
	h := sha256.New()
	out := io.MultiWriter(w, h)
	br := bufio.NewReaderSize(ops, 64<<10)
	var lit []byte
	copyBuf := make([]byte, 32<<10)
	for {
		op, rerr := br.ReadByte()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return sum, n, rerr
		}
		switch op {
		case opCopy:
			idx, uerr := readUvarint(br)
			if uerr != nil {
				return sum, n, readOpErr(uerr)
			}
			if idx >= blocks {
				return sum, n, ErrCorrupt
			}
			off := int64(idx) * block
			ln := block
			if basisSize-off < ln {
				ln = basisSize - off
			}
			k, cerr := io.CopyBuffer(out, io.NewSectionReader(basis, off, ln), copyBuf)
			n += k
			if cerr != nil {
				return sum, n, cerr
			}
			if k != ln {
				return sum, n, io.ErrUnexpectedEOF // the basis is shorter than it claims
			}
		case opLiteral:
			l, uerr := readUvarint(br)
			if uerr != nil {
				return sum, n, readOpErr(uerr)
			}
			if l == 0 || l > MaxLiteral {
				return sum, n, ErrCorrupt
			}
			if uint64(cap(lit)) < l {
				lit = make([]byte, l)
			}
			lit = lit[:l]
			if _, rerr := io.ReadFull(br, lit); rerr != nil {
				return sum, n, readOpErr(rerr)
			}
			k, werr := out.Write(lit)
			n += int64(k)
			if werr != nil {
				return sum, n, werr
			}
		default:
			return sum, n, ErrCorrupt
		}
	}
	h.Sum(sum[:0])
	return sum, n, nil
}
