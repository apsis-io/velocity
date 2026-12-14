package mem_test

import (
	"bytes"
	"encoding"
	"errors"
	"hash/maphash"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unsafe"

	"github.com/apsis-io/velocity/mem"
)

var (
	_ encoding.TextAppender  = mem.RO{}
	_ encoding.TextMarshaler = mem.RO{}
	_ io.WriterTo            = mem.RO{}

	_ io.Reader      = (*mem.Reader)(nil)
	_ io.ReaderAt    = (*mem.Reader)(nil)
	_ io.ByteScanner = (*mem.Reader)(nil)
	_ io.RuneScanner = (*mem.Reader)(nil)
	_ io.Seeker      = (*mem.Reader)(nil)
	_ io.WriterTo    = (*mem.Reader)(nil)
)

func TestROSizeAndBasics(t *testing.T) {
	t.Parallel()

	if got, want := unsafe.Sizeof(mem.RO{}), unsafe.Sizeof(""); got != want {
		t.Fatalf("sizeof(mem.RO) = %d, want %d (same as string)", got, want)
	}

	b := []byte("hello world")
	rb := mem.B(b)
	rs := mem.S("hello world")

	if rb.Len() != 11 || rs.Len() != 11 || rb.IsEmpty() || !mem.B(nil).IsEmpty() || !mem.S("").IsEmpty() {
		t.Fatal("Len / IsEmpty mismatch")
	}

	if rb.At(0) != 'h' || rs.At(10) != 'd' {
		t.Fatal("At mismatch")
	}

	if !rb.Equal(rs) || !mem.Equal(rb, rs) || !rb.EqualBytes(b) || !rb.EqualString("hello world") {
		t.Fatal("Equal mismatch")
	}

	if !rb.Slice(0, 5).EqualString("hello") || !rs.SliceFrom(6).EqualString("world") || !rb.SliceTo(5).EqualString("hello") {
		t.Fatal("Slice / SliceFrom / SliceTo mismatch")
	}

	if mem.Compare(mem.S("abc"), mem.S("abd")) >= 0 || !mem.S("abc").Less(mem.S("abd")) {
		t.Fatal("Compare / Less mismatch")
	}

	seed := maphash.MakeSeed()
	if rb.Hash(seed) != rs.Hash(seed) {
		t.Fatal("Hash(B) != Hash(S) for identical content")
	}
}

func TestROCopyIsolationAndWriteTo(t *testing.T) {
	t.Parallel()

	raw := []byte("secret-token")
	r := mem.B(raw)

	strCopy := r.StringCopy()
	bytesCopy := r.BytesCopy()

	marshaled, err := r.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}

	appended, err := r.AppendText([]byte("pre:"))
	if err != nil {
		t.Fatalf("AppendText: %v", err)
	}

	// Mutate raw backing slice; none of the copies may change.
	copy(raw, "XXXXXXXXXXXX")

	if strCopy != "secret-token" {
		t.Fatalf("StringCopy aliased mutable slice: got %q", strCopy)
	}

	if string(bytesCopy) != "secret-token" {
		t.Fatalf("BytesCopy aliased mutable slice: got %q", bytesCopy)
	}

	if string(marshaled) != "secret-token" {
		t.Fatalf("MarshalText aliased mutable slice: got %q", marshaled)
	}

	if string(appended) != "pre:secret-token" {
		t.Fatalf("AppendText = %q, want pre:secret-token", appended)
	}

	// Multi-chunk WriteTo (> 4096 bytes) + mutating writer cannot corrupt mem.S.
	big := strings.Repeat("abcdefghij", 1000)

	var out bytes.Buffer

	mw := &mutatingWriter{dst: &out}

	n, err := mem.S(big).WriteTo(mw)
	if err != nil || n != int64(len(big)) {
		t.Fatalf("WriteTo = (%d, %v), want (%d, nil)", n, err, len(big))
	}

	if out.String() != big {
		t.Fatal("WriteTo output mismatch")
	}

	if big[0] != 'a' {
		t.Fatal("mutatingWriter corrupted immutable string")
	}
}

type mutatingWriter struct{ dst *bytes.Buffer }

func (w *mutatingWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	// Deliberately scribble over p to prove WriteTo never hands out aliased storage.
	clear(p)

	return n, err
}

func TestROOpsAndUnicodeFold(t *testing.T) {
	t.Parallel()

	r := mem.B([]byte("  Hello, Kelvin & 世界!  "))

	trimmed := mem.TrimSpace(r)
	if !trimmed.EqualString("Hello, Kelvin & 世界!") {
		t.Fatalf("TrimSpace = %q", trimmed.StringCopy())
	}

	if !mem.HasPrefix(trimmed, mem.S("Hello")) || !mem.HasSuffix(trimmed, mem.S("世界!")) {
		t.Fatal("HasPrefix / HasSuffix failed")
	}

	if !mem.HasPrefixFold(trimmed, mem.S("hELLo, k")) {
		t.Fatal("HasPrefixFold failed on ASCII + Kelvin sign")
	}

	if !mem.HasSuffixFold(trimmed, mem.S("KELVIN & 世界!")) {
		t.Fatal("HasSuffixFold failed on Kelvin sign")
	}

	if !mem.ContainsFold(trimmed, mem.S("kelvin")) || mem.ContainsFold(trimmed, mem.S("celsius")) {
		t.Fatal("ContainsFold mismatch")
	}

	if !mem.EqualFold(mem.S("Kelvin"), mem.S("KELVIN")) {
		t.Fatal("EqualFold mismatch")
	}

	before, after, ok := mem.Cut(trimmed, mem.S(" & "))
	if !ok || !before.EqualString("Hello, Kelvin") || !after.EqualString("世界!") {
		t.Fatalf("Cut = (%q, %q, %v)", before.StringCopy(), after.StringCopy(), ok)
	}

	if rest, ok := mem.CutPrefix(trimmed, mem.S("Hello, ")); !ok || !rest.EqualString("Kelvin & 世界!") {
		t.Fatalf("CutPrefix = (%q, %v)", rest.StringCopy(), ok)
	}

	if head, ok := mem.CutSuffix(trimmed, mem.S("!")); !ok || !head.EqualString("Hello, Kelvin & 世界") {
		t.Fatalf("CutSuffix = (%q, %v)", head.StringCopy(), ok)
	}

	if !mem.ValidUTF8(trimmed) || mem.RuneCount(mem.S("世界")) != 2 || !mem.FullRune(mem.S("世")) {
		t.Fatal("UTF-8 helpers failed")
	}

	ru, sz := mem.DecodeRune(mem.S("世界"))
	if ru != '世' || sz != 3 {
		t.Fatalf("DecodeRune = (%q, %d)", ru, sz)
	}

	ru, sz = mem.DecodeLastRune(mem.S("世界"))
	if ru != '界' || sz != 3 {
		t.Fatalf("DecodeLastRune = (%q, %d)", ru, sz)
	}

	if mem.Count(mem.S("banana"), mem.S("an")) != 2 || mem.IndexByte(mem.S("abc"), 'b') != 1 || mem.LastIndexByte(mem.S("abcb"), 'b') != 3 {
		t.Fatal("Count / IndexByte / LastIndexByte failed")
	}
}

func TestROIterators(t *testing.T) {
	t.Parallel()

	// Lines matches strings.Lines.
	var lines []string
	for line := range mem.Lines(mem.S("a\nb\nc")) {
		lines = append(lines, line.StringCopy())
	}

	if len(lines) != 3 || lines[0] != "a\n" || lines[1] != "b\n" || lines[2] != "c" {
		t.Fatalf("Lines = %q", lines)
	}

	// SplitSeq + early break.
	var parts []string
	for p := range mem.SplitSeq(mem.B([]byte("k1=v1,k2=v2,k3=v3")), mem.S(",")) {
		parts = append(parts, p.StringCopy())
		if len(parts) == 2 {
			break
		}
	}

	if len(parts) != 2 || parts[0] != "k1=v1" || parts[1] != "k2=v2" {
		t.Fatalf("SplitSeq = %q", parts)
	}

	// FieldsSeq & AppendFields.
	fields := mem.AppendFields(nil, mem.S("  one\t two\nthree  "))
	if len(fields) != 3 || !fields[0].EqualString("one") || !fields[1].EqualString("two") || !fields[2].EqualString("three") {
		t.Fatalf("AppendFields mismatch: %d", len(fields))
	}

	// FieldsFuncSeq.
	csv := mem.AppendFieldsFunc(nil, mem.S("a:b;c"), func(r rune) bool { return r == ':' || r == ';' })
	if len(csv) != 3 || !csv[2].EqualString("c") {
		t.Fatal("AppendFieldsFunc mismatch")
	}

	// Runes.
	var runeCount int

	for _, ru := range mem.Runes(mem.S("αβ")) {
		if !unicode.IsLetter(ru) {
			t.Fatalf("unexpected rune %q", ru)
		}

		runeCount++
	}

	if runeCount != 2 {
		t.Fatalf("runeCount = %d, want 2", runeCount)
	}
}

func TestROParseAndErrorIsolation(t *testing.T) {
	t.Parallel()

	if v, err := mem.ParseInt(mem.B([]byte("-42")), 10, 64); err != nil || v != -42 {
		t.Fatalf("ParseInt = (%d, %v)", v, err)
	}

	if v, err := mem.ParseUint(mem.S("ff"), 16, 64); err != nil || v != 255 {
		t.Fatalf("ParseUint = (%d, %v)", v, err)
	}

	if v, err := mem.ParseFloat(mem.B([]byte("3.25")), 64); err != nil || v != 3.25 {
		t.Fatalf("ParseFloat = (%v, %v)", v, err)
	}

	if v, err := mem.ParseBool(mem.S("true")); err != nil || !v {
		t.Fatalf("ParseBool = (%v, %v)", v, err)
	}

	// Error Num must not alias mutated backing []byte.
	bad := []byte("not-a-num")

	_, err := mem.ParseInt(mem.B(bad), 10, 64)
	if err == nil {
		t.Fatal("expected parse error")
	}

	copy(bad, "XXXXXXXXX")

	var ne *strconv.NumError
	if !errors.As(err, &ne) || ne.Num != "not-a-num" {
		t.Fatalf("NumError.Num aliased mutated slice: got %q", ne.Num)
	}
}

func TestReader(t *testing.T) {
	t.Parallel()

	rd := mem.NewReader(mem.B([]byte("a世z")))
	if rd.Size() != 5 || rd.Len() != 5 {
		t.Fatalf("Size/Len = (%d, %d), want (5, 5)", rd.Size(), rd.Len())
	}

	b, err := rd.ReadByte()
	if err != nil || b != 'a' {
		t.Fatalf("ReadByte = (%q, %v)", b, err)
	}

	if err := rd.UnreadByte(); err != nil {
		t.Fatalf("UnreadByte: %v", err)
	}

	ru, sz, err := rd.ReadRune()
	if err != nil || ru != 'a' || sz != 1 {
		t.Fatalf("ReadRune #1 = (%q, %d, %v)", ru, sz, err)
	}

	ru, sz, err = rd.ReadRune()
	if err != nil || ru != '世' || sz != 3 {
		t.Fatalf("ReadRune #2 = (%q, %d, %v)", ru, sz, err)
	}

	if err := rd.UnreadRune(); err != nil {
		t.Fatalf("UnreadRune: %v", err)
	}

	var atBuf [3]byte
	if n, err := rd.ReadAt(atBuf[:], 1); err != nil || n != 3 || string(atBuf[:]) != "世" {
		t.Fatalf("ReadAt = (%d, %q, %v)", n, atBuf[:], err)
	}

	pos, err := rd.Seek(0, io.SeekStart)
	if err != nil || pos != 0 {
		t.Fatalf("Seek = (%d, %v)", pos, err)
	}

	var out bytes.Buffer
	if n, err := rd.WriteTo(&out); err != nil || n != 5 || out.String() != "a世z" {
		t.Fatalf("WriteTo = (%d, %q, %v)", n, out.String(), err)
	}

	rd.Reset(mem.S("hi"))

	all, err := io.ReadAll(rd)
	if err != nil || string(all) != "hi" {
		t.Fatalf("ReadAll after Reset = (%q, %v)", all, err)
	}
}

func TestRWSplitAtAndChunksDisjointParallel(t *testing.T) {
	t.Parallel()

	rw := mem.AllocRW(64)
	rw.Fill('A')

	left, right := rw.SplitAt(32)
	if left.Len() != 32 || right.Len() != 32 || cap(left.Bytes()) != 32 || cap(right.Bytes()) != 32 {
		t.Fatalf("SplitAt cap/len mismatch: left=(%d,%d) right=(%d,%d)", left.Len(), cap(left.Bytes()), right.Len(), cap(right.Bytes()))
	}

	// Appending to left.Bytes() must allocate and NEVER bleed into right!
	extended := append(left.Bytes(), 'Z')
	if extended[32] != 'Z' || right.At(0) != 'A' {
		t.Fatal("append on capped left bled into right")
	}

	// Mutate disjoint Chunks concurrently under -race.
	var wg sync.WaitGroup

	chunkIdx := byte(0)

	for ch := range rw.Chunks(8) {
		val := '0' + chunkIdx
		chunkIdx++

		wg.Add(1)

		go func(c mem.RW, v byte) {
			defer wg.Done()

			c.Fill(v)
		}(ch, val)
	}

	wg.Wait()

	for i := range 64 {
		want := '0' + byte(i/8)
		if rw.At(i) != want {
			t.Fatalf("rw[%d] = %q, want %q", i, rw.At(i), want)
		}
	}

	if !rw.RO().Slice(0, 8).EqualString("00000000") {
		t.Fatalf("rw.RO() mismatch: %q", rw.RO().Slice(0, 8).StringCopy())
	}

	rw.Clear()

	if rw.At(0) != 0 || rw.At(63) != 0 {
		t.Fatal("Clear did not zero bytes")
	}
}
