package mem

import (
	"errors"
	"io"
	"unicode/utf8"
)

// Reader implements io.Reader, io.ReaderAt, io.ByteScanner, io.RuneScanner,
// io.Seeker, and io.WriterTo over an RO without copying its backing memory.
// The zero value operates like a Reader over an empty RO.
type Reader struct {
	r        RO
	i        int64
	prevRune int
}

// NewReader returns a new Reader reading from r.
func NewReader(r RO) *Reader {
	return &Reader{r: r, prevRune: -1}
}

// Reset resets the Reader to read from r.
func (rd *Reader) Reset(r RO) {
	*rd = Reader{r: r, prevRune: -1}
}

// Len returns the number of unread bytes remaining.
func (rd *Reader) Len() int {
	if rd.i >= int64(len(rd.r.s)) {
		return 0
	}

	return int(int64(len(rd.r.s)) - rd.i)
}

// Size returns the original length of the underlying RO.
func (rd *Reader) Size() int64 { return int64(len(rd.r.s)) }

// Read implements io.Reader.
func (rd *Reader) Read(b []byte) (int, error) {
	if rd.i >= int64(len(rd.r.s)) {
		return 0, io.EOF
	}

	rd.prevRune = -1
	n := copy(b, rd.r.s[rd.i:])
	rd.i += int64(n)

	return n, nil
}

// ReadAt implements io.ReaderAt.
func (rd *Reader) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("mem.Reader.ReadAt: negative offset")
	}

	if off >= int64(len(rd.r.s)) {
		return 0, io.EOF
	}

	n := copy(b, rd.r.s[off:])
	if n < len(b) {
		return n, io.EOF
	}

	return n, nil
}

// ReadByte implements io.ByteReader.
func (rd *Reader) ReadByte() (byte, error) {
	rd.prevRune = -1
	if rd.i >= int64(len(rd.r.s)) {
		return 0, io.EOF
	}

	b := rd.r.s[rd.i]
	rd.i++

	return b, nil
}

// UnreadByte implements io.ByteScanner.
func (rd *Reader) UnreadByte() error {
	if rd.i <= 0 {
		return errors.New("mem.Reader.UnreadByte: at beginning of slice")
	}

	rd.prevRune = -1
	rd.i--

	return nil
}

// ReadRune implements io.RuneReader.
func (rd *Reader) ReadRune() (rune, int, error) {
	if rd.i >= int64(len(rd.r.s)) {
		rd.prevRune = -1
		return 0, 0, io.EOF
	}

	rd.prevRune = int(rd.i)
	if c := rd.r.s[rd.i]; c < utf8.RuneSelf {
		rd.i++
		return rune(c), 1, nil
	}

	ch, size := utf8.DecodeRuneInString(rd.r.s[rd.i:])
	rd.i += int64(size)

	return ch, size, nil
}

// UnreadRune implements io.RuneScanner.
func (rd *Reader) UnreadRune() error {
	if rd.i <= 0 {
		return errors.New("mem.Reader.UnreadRune: at beginning of slice")
	}

	if rd.prevRune < 0 {
		return errors.New("mem.Reader.UnreadRune: previous operation was not ReadRune")
	}

	rd.i = int64(rd.prevRune)
	rd.prevRune = -1

	return nil
}

// Seek implements io.Seeker.
func (rd *Reader) Seek(offset int64, whence int) (int64, error) {
	rd.prevRune = -1

	var abs int64

	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = rd.i + offset
	case io.SeekEnd:
		abs = int64(len(rd.r.s)) + offset
	default:
		return 0, errors.New("mem.Reader.Seek: invalid whence")
	}

	if abs < 0 {
		return 0, errors.New("mem.Reader.Seek: negative position")
	}

	rd.i = abs

	return abs, nil
}

// WriteTo implements io.WriterTo.
func (rd *Reader) WriteTo(w io.Writer) (int64, error) {
	rd.prevRune = -1
	if rd.i >= int64(len(rd.r.s)) {
		return 0, nil
	}

	n, err := RO{s: rd.r.s[rd.i:]}.WriteTo(w)
	rd.i += n

	return n, err
}
