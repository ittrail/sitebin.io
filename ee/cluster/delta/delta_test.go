//go:build ee

package delta

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"testing"
)

func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	r.Read(b)
	return b
}

func sign(t testing.TB, basis []byte) Signature {
	t.Helper()
	sig, err := Sign(bytes.NewReader(basis), BlockSize(int64(len(basis))))
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// roundTrip diffs src against basis, patches, and checks bytes and sums. It
// returns the ops.
func roundTrip(t testing.TB, basis, src []byte) []byte {
	t.Helper()
	sig := sign(t, basis)
	var ops bytes.Buffer
	dsum, dn, err := Diff(sig, bytes.NewReader(src), &ops)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if dn != int64(ops.Len()) {
		t.Fatalf("Diff n = %d, ops %d", dn, ops.Len())
	}
	want := sha256.Sum256(src)
	if dsum != want {
		t.Fatalf("Diff sum is not sha256(src)")
	}
	opsCopy := append([]byte(nil), ops.Bytes()...)
	var out bytes.Buffer
	psum, pn, err := Patch(bytes.NewReader(basis), int64(len(basis)), &ops, &out)
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if !bytes.Equal(out.Bytes(), src) {
		t.Fatalf("Patch output differs (got %d bytes, want %d)", out.Len(), len(src))
	}
	if psum != want || pn != int64(len(src)) {
		t.Fatalf("Patch sum/n wrong: n=%d want %d", pn, len(src))
	}
	return opsCopy
}

// opStats walks well-formed ops.
func opStats(t testing.TB, ops []byte) (copies int, literal int) {
	t.Helper()
	br := bufio.NewReader(bytes.NewReader(ops))
	for {
		op, err := br.ReadByte()
		if err == io.EOF {
			return
		}
		switch op {
		case opCopy:
			if _, err := binary.ReadUvarint(br); err != nil {
				t.Fatal(err)
			}
			copies++
		case opLiteral:
			l, err := binary.ReadUvarint(br)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.CopyN(io.Discard, br, int64(l)); err != nil {
				t.Fatal(err)
			}
			literal += int(l)
		default:
			t.Fatalf("unknown op %#x", op)
		}
	}
}

func TestBlockSize(t *testing.T) {
	const gib = int64(1) << 30
	for _, c := range []struct {
		size int64
		want int
	}{
		{0, 16 << 10},
		{1, 16 << 10},
		{gib, 16 << 10},
		{gib + 1, 32 << 10},
		{4 * gib, 64 << 10},
		{10 * gib, 256 << 10},
	} {
		if got := BlockSize(c.size); got != c.want {
			t.Errorf("BlockSize(%d) = %d, want %d", c.size, got, c.want)
		}
	}
	// 10 GiB: the signature stays within the bound.
	b := BlockSize(10 * gib)
	n := int((10*gib + int64(b) - 1) / int64(b))
	sig := Signature{Block: b, Weak: make([]uint32, n), Strong: make([][StrongLen]byte, n)}
	raw, err := sig.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxBlocks*20+8 {
		t.Fatalf("signature is %d bytes", len(raw))
	}
	// A size beyond anything signable must not loop or overflow.
	if got := BlockSize(1<<62 + 5); got < MinBlock || got > MaxBlockSize {
		t.Fatalf("BlockSize(huge) = %d", got)
	}
}

func TestRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	base := randBytes(r, 5*MinBlock+1234) // short last block
	aligned := randBytes(r, 6*MinBlock)   // no short block

	overwrite := func(b []byte, off, n int) []byte {
		c := append([]byte(nil), b...)
		copy(c[off:off+n], randBytes(r, n))
		return c
	}
	cat := func(parts ...[]byte) []byte {
		var o []byte
		for _, p := range parts {
			o = append(o, p...)
		}
		return o
	}
	cases := map[string][2][]byte{
		"identical":         {base, base},
		"identical aligned": {aligned, aligned},
		"insert middle":     {base, cat(base[:40000], randBytes(r, 777), base[40000:])},
		"insert at start":   {base, cat(randBytes(r, 99), base)},
		"deletion":          {base, cat(base[:30000], base[35000:])},
		"page aligned":      {base, overwrite(base, 2*MinBlock, MinBlock)},
		"page unaligned":    {base, overwrite(base, 2*MinBlock+4321, MinBlock)},
		"page at the end":   {base, overwrite(base, len(base)-MinBlock, MinBlock)},
		"append":            {base, cat(base, randBytes(r, 50000))},
		"append aligned":    {aligned, cat(aligned, randBytes(r, 3))},
		"truncate":          {base, base[:len(base)-5000]},
		"truncate to block": {base, base[:3*MinBlock]},
		"truncate aligned":  {aligned, aligned[:4*MinBlock+17]},
		"empty basis":       {nil, base},
		"empty source":      {base, nil},
		"both empty":        {nil, nil},
		"tiny":              {[]byte("abc"), []byte("abcd")},
		"zeros":             {make([]byte, 3*MinBlock+5), make([]byte, 5*MinBlock+9)},
		"unrelated":         {base, randBytes(r, 4*MinBlock)},
		"source shorter":    {base, []byte("x")},
		"duplicate blocks": {cat(aligned[:MinBlock], aligned[:MinBlock], aligned[:MinBlock]),
			cat(aligned[:MinBlock], aligned[:MinBlock])},
		"swap blocks": {aligned, cat(aligned[MinBlock:2*MinBlock], aligned[:MinBlock], aligned[2*MinBlock:])},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) { roundTrip(t, c[0], c[1]) })
	}
}

func TestIdenticalSendsOnlyCopies(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	data := randBytes(r, 8<<20)
	ops := roundTrip(t, data, data)
	if len(ops)*100 >= len(data) {
		t.Fatalf("ops are %d bytes for %d", len(ops), len(data))
	}
	if _, lit := opStats(t, ops); lit != 0 {
		t.Fatalf("%d literal bytes for an identical file", lit)
	}
}

func TestPageEditsSendLittle(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	basis := randBytes(r, 8<<20)
	src := append([]byte(nil), basis...)
	for i := 0; i < 10; i++ {
		page := r.Intn(len(basis)/MinBlock - 1)
		off := page * MinBlock
		if i%2 == 1 {
			off += r.Intn(MinBlock) // unaligned
		}
		copy(src[off:off+MinBlock], randBytes(r, MinBlock))
	}
	ops := roundTrip(t, basis, src)
	if _, lit := opStats(t, ops); lit > 10*32<<10 {
		t.Fatalf("%d literal bytes", lit)
	}
}

func TestLongLiteralIsSplit(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	src := randBytes(r, 3*MaxLiteral+17)
	ops := roundTrip(t, []byte("basis"), src)
	br := bufio.NewReader(bytes.NewReader(ops))
	n := 0
	for {
		op, err := br.ReadByte()
		if err != nil {
			break
		}
		if op != opLiteral {
			t.Fatalf("op %#x", op)
		}
		l, err := binary.ReadUvarint(br)
		if err != nil {
			t.Fatal(err)
		}
		if l > MaxLiteral {
			t.Fatalf("literal of %d", l)
		}
		if _, err := io.CopyN(io.Discard, br, int64(l)); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 4 {
		t.Fatalf("%d literals", n)
	}
}

func uv(v uint64) []byte {
	return binary.AppendUvarint(nil, v)
}

func TestPatchRefusesCorrupt(t *testing.T) {
	basis := bytes.Repeat([]byte{7}, 2*MinBlock+10) // blocks 0, 1, 2 (short)
	lit := func(n int) []byte { return append(append([]byte{opLiteral}, uv(uint64(n))...), make([]byte, n)...) }
	cases := map[string][]byte{
		"index past basis":      append([]byte{opCopy}, uv(3)...),
		"index huge":            append([]byte{opCopy}, uv(1<<63)...),
		"index overflowing":     append([]byte{opCopy}, bytes.Repeat([]byte{0xff}, 11)...),
		"literal over max":      append([]byte{opLiteral}, uv(MaxLiteral+1)...),
		"literal absurd":        append([]byte{opLiteral}, uv(1<<62)...),
		"literal zero":          append([]byte{opLiteral}, uv(0)...),
		"unknown op":            {0x03},
		"op zero":               {0x00},
		"copy without index":    {opCopy},
		"cut index":             {opCopy, 0x80},
		"literal without len":   {opLiteral},
		"literal cut":           lit(100)[:50],
		"literal cut at length": lit(100)[:2],
		"good then bad":         append(lit(5), 0x09),
		"good then cut":         append(lit(5), opCopy),
	}
	for name, ops := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			_, _, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(ops), &out)
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt", err)
			}
		})
	}
	// A negative basis size is refused, not trusted.
	if _, _, err := Patch(bytes.NewReader(basis), -1, bytes.NewReader(nil), io.Discard); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("negative basis: %v", err)
	}
	// An empty stream is a valid, empty file.
	var out bytes.Buffer
	sum, n, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(nil), &out)
	if err != nil || n != 0 || sum != sha256.Sum256(nil) {
		t.Fatalf("empty ops: %v %d", err, n)
	}
	// The last block copies short.
	out.Reset()
	if _, n, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(append([]byte{opCopy}, uv(2)...)), &out); err != nil || n != 10 {
		t.Fatalf("short last block: n=%d err=%v", n, err)
	}
}

type failWriter struct{ after int }

func (f *failWriter) Write(p []byte) (int, error) {
	if f.after < len(p) {
		return 0, errors.New("disk full")
	}
	f.after -= len(p)
	return len(p), nil
}

func TestWriteErrorsPropagate(t *testing.T) {
	data := randBytes(rand.New(rand.NewSource(4)), 3*MinBlock)
	sig := sign(t, data)
	if _, _, err := Diff(sig, bytes.NewReader(data), &failWriter{after: 0}); err == nil {
		t.Fatal("Diff ignored a write error")
	}
	ops := roundTrip(t, data, data)
	if _, _, err := Patch(bytes.NewReader(data), int64(len(data)), bytes.NewReader(ops), &failWriter{after: 10}); err == nil || errors.Is(err, ErrCorrupt) {
		t.Fatalf("Patch write error: %v", err)
	}
}

func TestSignatureRoundTrip(t *testing.T) {
	data := randBytes(rand.New(rand.NewSource(5)), 4*MinBlock+99)
	sig := sign(t, data)
	if len(sig.Weak) != 5 || len(sig.Strong) != 5 {
		t.Fatalf("%d blocks", len(sig.Weak))
	}
	raw, err := sig.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 8+5*(4+StrongLen) {
		t.Fatalf("%d bytes", len(raw))
	}
	var back Signature
	if err := back.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if back.Block != sig.Block || len(back.Weak) != 5 {
		t.Fatal("round trip differs")
	}
	for i := range sig.Weak {
		if back.Weak[i] != sig.Weak[i] || back.Strong[i] != sig.Strong[i] {
			t.Fatalf("block %d differs", i)
		}
	}
	// the strong sum is the head of the block's SHA-256
	h := sha256.Sum256(data[:MinBlock])
	if !bytes.Equal(sig.Strong[0][:], h[:StrongLen]) {
		t.Fatal("strong sum is not the SHA-256 head")
	}
	// the empty file has an empty signature
	empty := sign(t, nil)
	if len(empty.Weak) != 0 {
		t.Fatal("empty file has blocks")
	}
}

func TestWeakSumIsRsyncs(t *testing.T) {
	p := []byte{1, 2, 3, 250}
	// a = 1+2+3+250, b = 4*1 + 3*2 + 2*3 + 1*250
	a, b := uint32(256), uint32(4+6+6+250)
	if got := weakSum(p); got != a|b<<16 {
		t.Fatalf("weak = %#x, want %#x", got, a|b<<16)
	}
}

func TestUnmarshalRefuses(t *testing.T) {
	good := sign(t, randBytes(rand.New(rand.NewSource(6)), 2*MinBlock))
	raw, err := good.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	hdr := func(block, n uint32, extra int) []byte {
		b := binary.BigEndian.AppendUint32(nil, block)
		b = binary.BigEndian.AppendUint32(b, n)
		return append(b, make([]byte, extra)...)
	}
	cases := map[string][]byte{
		"nil":             nil,
		"short header":    raw[:7],
		"missing entry":   raw[:len(raw)-1],
		"trailing byte":   append(append([]byte(nil), raw...), 0),
		"count too high":  hdr(MinBlock, 3, 2*20),
		"count over max":  hdr(MinBlock, MaxBlocks+1, 0),
		"count absurd":    hdr(MinBlock, 0xffffffff, 0),
		"block too small": hdr(MinBlock-1, 0, 0),
		"block zero":      hdr(0, 0, 0),
		"block too big":   hdr(MaxBlockSize+1, 0, 0),
		"block absurd":    hdr(0xffffffff, 0, 0),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			var s Signature
			if err := s.UnmarshalBinary(b); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	var ok Signature
	if err := ok.UnmarshalBinary(hdr(MinBlock, 0, 0)); err != nil {
		t.Fatalf("empty signature refused: %v", err)
	}
	// Marshal refuses what Unmarshal would.
	if _, err := (Signature{Block: MinBlock, Weak: make([]uint32, 2), Strong: make([][StrongLen]byte, 1)}).MarshalBinary(); err == nil {
		t.Fatal("mismatched slices marshalled")
	}
	if _, err := (Signature{Block: 5}).MarshalBinary(); err == nil {
		t.Fatal("bad block marshalled")
	}
}

func TestDiffRefusesBadSignature(t *testing.T) {
	for name, s := range map[string]Signature{
		"block 0":    {},
		"mismatched": {Block: MinBlock, Weak: make([]uint32, 1)},
		"too many":   {Block: MinBlock, Weak: make([]uint32, MaxBlocks+1), Strong: make([][StrongLen]byte, MaxBlocks+1)},
	} {
		if _, _, err := Diff(s, bytes.NewReader([]byte("x")), io.Discard); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSignRefusesBadBlock(t *testing.T) {
	for _, b := range []int{0, -1, MinBlock - 1, MaxBlockSize + 1} {
		if _, err := Sign(bytes.NewReader(nil), b); err == nil {
			t.Errorf("block %d accepted", b)
		}
	}
}

// slowReader returns one byte at a time, with an empty read between them.
type slowReader struct {
	b    []byte
	flip bool
}

func (s *slowReader) Read(p []byte) (int, error) {
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	s.flip = !s.flip
	if s.flip {
		return 0, nil
	}
	p[0] = s.b[0]
	s.b = s.b[1:]
	return 1, nil
}

func TestDiffToleratesShortReads(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	basis := randBytes(r, MinBlock+100)
	src := append(append([]byte(nil), basis[:MinBlock]...), randBytes(r, 300)...)
	sig := sign(t, basis)
	var ops bytes.Buffer
	sum, _, err := Diff(sig, &slowReader{b: src}, &ops)
	if err != nil {
		t.Fatal(err)
	}
	if sum != sha256.Sum256(src) {
		t.Fatal("sum")
	}
	var out bytes.Buffer
	if _, _, err := Patch(bytes.NewReader(basis), int64(len(basis)), &ops, &out); err != nil || !bytes.Equal(out.Bytes(), src) {
		t.Fatalf("patch: %v", err)
	}
}

type limitWriter struct{ left int }

func (l *limitWriter) Write(p []byte) (int, error) {
	if len(p) > l.left {
		return 0, errors.New("limit")
	}
	l.left -= len(p)
	return len(p), nil
}

func fuzzBasis() []byte { return randBytes(rand.New(rand.NewSource(99)), 2*MinBlock+10) }

func FuzzPatch(f *testing.F) {
	basis := fuzzBasis()
	changed := append([]byte(nil), basis...)
	changed[5] ^= 1
	changed = append(changed, "tail"...)
	sig := sign(f, basis)
	var good bytes.Buffer
	if _, _, err := Diff(sig, bytes.NewReader(changed), &good); err != nil {
		f.Fatal(err)
	}
	f.Add(good.Bytes())
	f.Add([]byte{})
	f.Add([]byte{opCopy, 0})
	f.Add([]byte{opCopy, 2})
	f.Add([]byte{opCopy, 3})
	f.Add(append([]byte{opLiteral}, uv(MaxLiteral+1)...))
	f.Add(append([]byte{opLiteral}, uv(1<<62)...))
	f.Add([]byte{opLiteral, 5, 'a', 'b'})
	f.Add([]byte{opCopy, 0x80})
	f.Add(bytes.Repeat([]byte{0xff}, 20))
	f.Fuzz(func(t *testing.T, ops []byte) {
		var out bytes.Buffer
		sum, n, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(ops), io.MultiWriter(&limitWriter{left: 8 << 20}, &out))
		if err == nil {
			if int64(out.Len()) != n || sum != sha256.Sum256(out.Bytes()) {
				t.Fatalf("n/sum disagree with the output")
			}
		}
	})
}

func FuzzUnmarshal(f *testing.F) {
	sig := sign(f, fuzzBasis())
	raw, err := sig.MarshalBinary()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(raw)
	f.Add(raw[:len(raw)-1])
	f.Add([]byte{})
	f.Add(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, MinBlock), 0))
	f.Add(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, MinBlock), 0xffffffff))
	f.Add(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 0xffffffff), 1))
	src := fuzzBasis()
	f.Fuzz(func(t *testing.T, b []byte) {
		var s Signature
		if err := s.UnmarshalBinary(b); err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v", err)
			}
			return
		}
		back, err := s.MarshalBinary()
		if err != nil || !bytes.Equal(back, b) {
			t.Fatalf("accepted signature does not marshal back")
		}
		if s.Block > 1<<20 {
			return // keep the fuzz fast: the buffer is two blocks
		}
		var ops bytes.Buffer
		if _, _, err := Diff(s, bytes.NewReader(src), &ops); err != nil {
			t.Fatalf("Diff: %v", err)
		}
	})
}

// budgetReader hands out data in small reads and fails the moment more than
// limit bytes have been strong-hashed since it was made, so a regression in
// Diff's hashing budget fails on the counter instead of hanging the test.
type budgetReader struct {
	data  []byte
	chunk int
	start int64
	limit int64
}

var errOverBudget = errors.New("strong hashing over budget")

func (b *budgetReader) Read(p []byte) (int, error) {
	if strongBytes.Load()-b.start > b.limit {
		return 0, errOverBudget
	}
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.chunk, len(b.data))
	copy(p, b.data[:n])
	b.data = b.data[n:]
	return n, nil
}

// diffBudgeted diffs src against sig and holds the strong hashing to the
// literal bound 4*|src| + 3 blocks (not derived from creditPerByte, so
// changing the constant cannot move the limit).
func diffBudgeted(t testing.TB, sig Signature, src []byte, chunk int) (ops []byte, hashed int64) {
	t.Helper()
	limit := int64(4*len(src) + 3*sig.Block)
	start := strongBytes.Load()
	var buf bytes.Buffer
	sum, _, err := Diff(sig, &budgetReader{data: src, chunk: chunk, start: start, limit: limit}, &buf)
	hashed = strongBytes.Load() - start
	if errors.Is(err, errOverBudget) {
		t.Fatalf("hashed more than %d bytes for %d source bytes", limit, len(src))
	}
	if err != nil {
		t.Fatal(err)
	}
	if hashed > limit {
		t.Fatalf("hashed %d bytes for %d source bytes (limit %d)", hashed, len(src), limit)
	}
	if sum != sha256.Sum256(src) {
		t.Fatal("sum")
	}
	return buf.Bytes(), hashed
}

func TestHostileSignatureCostsBoundedHashing(t *testing.T) {
	// Every position of the source is a weak hit for the signature, and the
	// strong sum never agrees. Zeros are a constant run (the repeated window
	// is skipped outright); an alternating pattern has two distinct windows
	// and no skip applies, so only the budget holds the hashing down.
	for _, c := range []struct{ block, src, chunk int }{
		{MinBlock, 256 << 10, 4 << 10},
		{1 << 20, 1<<20 + 64<<10, 1 << 10},
	} {
		for _, kind := range []string{"zeros", "alternating"} {
			src := make([]byte, c.src)
			if kind == "alternating" {
				for i := range src {
					src[i] = byte(1 + i%2)
				}
			}
			hostile := Signature{
				Block:  c.block,
				Weak:   []uint32{weakSum(src[:c.block]), weakSum(src[1 : c.block+1])},
				Strong: [][StrongLen]byte{{1, 2, 3}, {4, 5, 6}},
			}
			ops, _ := diffBudgeted(t, hostile, src, c.chunk)
			if copies, lit := opStats(t, ops); copies != 0 || lit != len(src) {
				t.Fatalf("%s, block %d: copies=%d literal=%d", kind, c.block, copies, lit)
			}
		}
	}
}

func TestZeroBlockAgainstSpacesCostsBoundedHashing(t *testing.T) {
	// An honest case: the basis holds a block of zeros, the source a run of
	// spaces, and at 16 KiB blocks the weak sums of both are 0.
	r := rand.New(rand.NewSource(8))
	basis := append(make([]byte, 2*MinBlock), randBytes(r, MinBlock+50)...)
	src := bytes.Repeat([]byte{' '}, 256<<10)
	if weakSum(src[:MinBlock]) != weakSum(basis[:MinBlock]) {
		t.Fatal("premise: the weak sums collide")
	}
	ops, _ := diffBudgeted(t, sign(t, basis), src, 4<<10)
	var out bytes.Buffer
	if _, _, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(ops), &out); err != nil || !bytes.Equal(out.Bytes(), src) {
		t.Fatalf("patch: %v", err)
	}
}

func TestIdenticalFileNeedsLittleHashing(t *testing.T) {
	data := randBytes(rand.New(rand.NewSource(9)), 2<<20)
	ops, hashed := diffBudgeted(t, sign(t, data), data, 64<<10)
	if hashed > int64(len(data)) {
		t.Fatalf("hashed %d bytes for %d", hashed, len(data))
	}
	if copies, lit := opStats(t, ops); lit != 0 || copies != len(data)/MinBlock {
		t.Fatalf("copies=%d literal=%d", copies, lit)
	}
}

func spaces(n int) []byte { return bytes.Repeat([]byte{' '}, n) }

// A constant run that collides with the basis by weak sum must not use up
// the credit a true block right behind it needs.
func TestConstantRunDoesNotStarveTheBlockAfterIt(t *testing.T) {
	const K = 4
	for _, run := range []int{MinBlock + 10, MinBlock + 5000, 2 * MinBlock, 30000} {
		basis := make([]byte, MinBlock) // a zero block: weak 0, like spaces
		var src []byte
		for i := 0; i < K; i++ {
			blk := append(spaces(MinBlock-2), byte('a'+i), 'Z')
			basis = append(basis, blk...)
			src = append(src, spaces(run)...)
			src = append(src, blk[MinBlock-2:]...)
		}
		ops, _ := diffBudgeted(t, sign(t, basis), src, 4<<10)
		if copies, _ := opStats(t, ops); copies != K {
			t.Errorf("run %d: %d of %d blocks found", run, copies, K)
		}
		var out bytes.Buffer
		if _, _, err := Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(ops), &out); err != nil || !bytes.Equal(out.Bytes(), src) {
			t.Fatalf("run %d: patch: %v", run, err)
		}
	}
}

func TestSpacePaddedRecordsWithAnInsertSendTheInsert(t *testing.T) {
	basis := make([]byte, MinBlock)
	for i := 0; i < 40; i++ {
		basis = append(basis, spaces(MinBlock-2)...)
		basis = append(basis, byte('a'+i%26), byte('A'+i/26))
	}
	for _, at := range []int{1, 20} {
		off := at * MinBlock
		src := append(append(append([]byte(nil), basis[:off]...), spaces(10)...), basis[off:]...)
		ops, _ := diffBudgeted(t, sign(t, basis), src, 64<<10)
		copies, lit := opStats(t, ops)
		if lit != 10 || copies != 41 {
			t.Errorf("insert at record %d: copies %d of 41, literal %d (want 10)", at, copies, lit)
		}
	}
}

// The chunked reader must not change what Diff finds.
func TestDiffIsIndependentOfReadSizes(t *testing.T) {
	r := rand.New(rand.NewSource(10))
	basis := randBytes(r, 3*MinBlock+7)
	src := append(append([]byte(nil), basis[:20000]...), append(randBytes(r, 50), basis[20000:]...)...)
	sig := sign(t, basis)
	var want []byte
	for _, chunk := range []int{1 << 20, 4 << 10, 1000, 7} {
		var buf bytes.Buffer
		if _, _, err := Diff(sig, &budgetReader{data: src, chunk: chunk, limit: 1 << 40}, &buf); err != nil {
			t.Fatal(err)
		}
		if want == nil {
			want = buf.Bytes()
		} else if !bytes.Equal(want, buf.Bytes()) {
			t.Fatalf("chunk %d changes the ops", chunk)
		}
	}
}

func TestSignBlockCount(t *testing.T) {
	for _, k := range []int{0, 1, 2, 5} {
		for _, extra := range []int{0, 1} {
			if k == 0 && extra == 0 {
				// the empty file: no blocks
				if sig := sign(t, nil); len(sig.Weak) != 0 {
					t.Fatalf("empty file: %d blocks", len(sig.Weak))
				}
				continue
			}
			data := make([]byte, k*MinBlock+extra)
			sig, err := Sign(bytes.NewReader(data), MinBlock)
			if err != nil {
				t.Fatal(err)
			}
			want := k
			if extra > 0 {
				want++
			}
			if len(sig.Weak) != want || len(sig.Strong) != want {
				t.Errorf("%d blocks + %d bytes: got %d blocks, want %d", k, extra, len(sig.Weak), want)
			}
		}
	}
}

func TestUnmarshalRefusesAnImplausibleBlock(t *testing.T) {
	// BlockSize only doubles past MinBlock when more than MaxBlocks/2 blocks
	// are needed, so a bigger block with fewer is not a signature of a file.
	mk := func(block, n int) Signature {
		return Signature{Block: block, Weak: make([]uint32, n), Strong: make([][StrongLen]byte, n)}
	}
	if _, err := mk(2*MinBlock, 3).MarshalBinary(); err == nil {
		t.Fatal("Marshal accepted an implausible block")
	}
	raw := binary.BigEndian.AppendUint32(nil, 2*MinBlock)
	raw = binary.BigEndian.AppendUint32(raw, 3)
	raw = append(raw, make([]byte, 3*20)...)
	var s Signature
	if err := s.UnmarshalBinary(raw); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
	// every legitimate pairing BlockSize can make passes
	for _, size := range []int64{0, 1, 1 << 30, 1<<30 + 1, 4 << 30, 4<<30 + 1, 10 << 30, 100 << 30} {
		b := BlockSize(size)
		n := int((size + int64(b) - 1) / int64(b))
		raw, err := mk(b, n).MarshalBinary()
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		var back Signature
		if err := back.UnmarshalBinary(raw); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
	}
}

// edit applies one random insert, delete or overwrite, often at or next to a
// block boundary. Data is low entropy half of the time.
func edit(r *rand.Rand, b []byte, lowEntropy bool) []byte {
	fill := func(n int) []byte {
		if lowEntropy {
			x := make([]byte, n)
			for i := range x {
				x[i] = "\x00 "[r.Intn(2)]
			}
			return x
		}
		return randBytes(r, n)
	}
	pos := r.Intn(len(b) + 1)
	if r.Intn(2) == 0 {
		pos = (r.Intn(len(b)/MinBlock+1)*MinBlock + r.Intn(3) - 1)
		if pos < 0 {
			pos = 0
		}
		if pos > len(b) {
			pos = len(b)
		}
	}
	n := r.Intn(3 * MinBlock / 2)
	switch r.Intn(3) {
	case 0: // insert
		return append(append(append([]byte(nil), b[:pos]...), fill(n)...), b[pos:]...)
	case 1: // delete
		end := pos + n
		if end > len(b) {
			end = len(b)
		}
		return append(append([]byte(nil), b[:pos]...), b[end:]...)
	default: // overwrite in place
		end := pos + n
		if end > len(b) {
			end = len(b)
		}
		c := append([]byte(nil), b...)
		copy(c[pos:end], fill(end-pos))
		return c
	}
}

func TestRandomEditSequences(t *testing.T) {
	r := rand.New(rand.NewSource(2026))
	for i := 0; i < 80; i++ {
		low := i%2 == 1
		size := r.Intn(6 * MinBlock)
		var basis []byte
		if low {
			basis = make([]byte, size)
			for j := range basis {
				basis[j] = "\x00 "[r.Intn(2)]
			}
		} else {
			basis = randBytes(r, size)
		}
		src := basis
		for e := r.Intn(4) + 1; e > 0; e-- {
			src = edit(r, src, low)
		}
		roundTrip(t, basis, src)
	}
}
