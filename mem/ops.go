package mem

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Append appends the bytes of r to dst and returns the extended slice.
func Append(dst []byte, r RO) []byte { return r.Append(dst) }

// Equal reports whether a and b contain identical bytes.
func Equal(a, b RO) bool { return a.s == b.s }

// EqualFold reports whether a and b are equal under simple Unicode
// case-folding.
func EqualFold(a, b RO) bool { return strings.EqualFold(a.s, b.s) }

// Compare returns an integer comparing a and b lexicographically.
func Compare(a, b RO) int { return a.Compare(b) }

// Contains reports whether substr is within r.
func Contains(r, substr RO) bool { return strings.Contains(r.s, substr.s) }

// ContainsByte reports whether c is within r.
func ContainsByte(r RO, c byte) bool { return strings.IndexByte(r.s, c) >= 0 }

// ContainsAny reports whether any Unicode code point in chars is within r.
func ContainsAny(r RO, chars string) bool { return strings.ContainsAny(r.s, chars) }

// Count counts the number of non-overlapping instances of substr in r.
func Count(r, substr RO) int { return strings.Count(r.s, substr.s) }

// HasPrefix reports whether r begins with prefix.
func HasPrefix(r, prefix RO) bool { return strings.HasPrefix(r.s, prefix.s) }

// HasSuffix reports whether r ends with suffix.
func HasSuffix(r, suffix RO) bool { return strings.HasSuffix(r.s, suffix.s) }

// HasPrefixFold reports whether r begins with prefix under simple Unicode
// case-folding.
func HasPrefixFold(r, prefix RO) bool {
	if len(prefix.s) == 0 {
		return true
	}

	sr, pr := r.s, prefix.s
	for len(pr) > 0 {
		if len(sr) == 0 {
			return false
		}

		if pr[0] < utf8.RuneSelf && sr[0] < utf8.RuneSelf {
			sc, pc := sr[0], pr[0]
			if sc != pc {
				if 'A' <= sc && sc <= 'Z' {
					sc += 'a' - 'A'
				}

				if 'A' <= pc && pc <= 'Z' {
					pc += 'a' - 'A'
				}

				if sc != pc {
					return false
				}
			}

			sr, pr = sr[1:], pr[1:]

			continue
		}

		sRune, sSize := utf8.DecodeRuneInString(sr)
		pRune, pSize := utf8.DecodeRuneInString(pr)

		if !runeEqualFold(sRune, pRune) {
			return false
		}

		sr, pr = sr[sSize:], pr[pSize:]
	}

	return true
}

// HasSuffixFold reports whether r ends with suffix under simple Unicode
// case-folding.
func HasSuffixFold(r, suffix RO) bool {
	if len(suffix.s) == 0 {
		return true
	}

	sr, sf := r.s, suffix.s
	for len(sf) > 0 {
		if len(sr) == 0 {
			return false
		}

		sb, fb := sr[len(sr)-1], sf[len(sf)-1]
		if sb < utf8.RuneSelf && fb < utf8.RuneSelf {
			if sb != fb {
				if 'A' <= sb && sb <= 'Z' {
					sb += 'a' - 'A'
				}

				if 'A' <= fb && fb <= 'Z' {
					fb += 'a' - 'A'
				}

				if sb != fb {
					return false
				}
			}

			sr, sf = sr[:len(sr)-1], sf[:len(sf)-1]

			continue
		}

		sRune, sSize := utf8.DecodeLastRuneInString(sr)
		fRune, fSize := utf8.DecodeLastRuneInString(sf)

		if !runeEqualFold(sRune, fRune) {
			return false
		}

		sr, sf = sr[:len(sr)-sSize], sf[:len(sf)-fSize]
	}

	return true
}

// ContainsFold reports whether r contains substr under simple Unicode
// case-folding.
func ContainsFold(r, substr RO) bool {
	if len(substr.s) == 0 {
		return true
	}

	sr := r.s
	for len(sr) > 0 {
		if HasPrefixFold(RO{s: sr}, substr) {
			return true
		}

		if sr[0] < utf8.RuneSelf {
			sr = sr[1:]
		} else {
			_, size := utf8.DecodeRuneInString(sr)
			sr = sr[size:]
		}
	}

	return false
}

func runeEqualFold(a, b rune) bool {
	if a == b {
		return true
	}

	if a < b {
		a, b = b, a
	}

	if a < utf8.RuneSelf {
		return 'A' <= b && b <= 'Z' && a == b+'a'-'A'
	}

	r := unicode.SimpleFold(b)
	for r != b && r < a {
		r = unicode.SimpleFold(r)
	}

	return r == a
}

// Index returns the index of the first instance of substr in r, or -1 if
// substr is not present.
func Index(r, substr RO) int { return strings.Index(r.s, substr.s) }

// IndexByte returns the index of the first instance of c in r, or -1 if c is
// not present.
func IndexByte(r RO, c byte) int { return strings.IndexByte(r.s, c) }

// IndexAny returns the index of the first instance of any Unicode code point
// from chars in r, or -1.
func IndexAny(r RO, chars string) int { return strings.IndexAny(r.s, chars) }

// IndexFunc returns the index into r of the first Unicode code point
// satisfying f(c), or -1.
func IndexFunc(r RO, f func(rune) bool) int { return strings.IndexFunc(r.s, f) }

// LastIndex returns the index of the last instance of substr in r, or -1.
func LastIndex(r, substr RO) int { return strings.LastIndex(r.s, substr.s) }

// LastIndexByte returns the index of the last instance of c in r, or -1.
func LastIndexByte(r RO, c byte) int { return strings.LastIndexByte(r.s, c) }

// LastIndexAny returns the index of the last instance of any Unicode code
// point from chars in r, or -1.
func LastIndexAny(r RO, chars string) int { return strings.LastIndexAny(r.s, chars) }

// LastIndexFunc returns the index into r of the last Unicode code point
// satisfying f(c), or -1.
func LastIndexFunc(r RO, f func(rune) bool) int { return strings.LastIndexFunc(r.s, f) }

// Cut slices r around the first instance of sep, returning the views before
// and after sep.
func Cut(r, sep RO) (before, after RO, found bool) {
	b, a, ok := strings.Cut(r.s, sep.s)
	return RO{s: b}, RO{s: a}, ok
}

// CutPrefix returns r without the provided leading prefix and reports whether
// it found the prefix.
func CutPrefix(r, prefix RO) (after RO, found bool) {
	a, ok := strings.CutPrefix(r.s, prefix.s)
	return RO{s: a}, ok
}

// CutSuffix returns r without the provided ending suffix and reports whether
// it found the suffix.
func CutSuffix(r, suffix RO) (before RO, found bool) {
	b, ok := strings.CutSuffix(r.s, suffix.s)
	return RO{s: b}, ok
}

// Trim returns a sub-view of r with all leading and trailing Unicode code
// points contained in cutset removed.
func Trim(r RO, cutset string) RO { return RO{s: strings.Trim(r.s, cutset)} }

// TrimLeft returns a sub-view of r with all leading Unicode code points
// contained in cutset removed.
func TrimLeft(r RO, cutset string) RO { return RO{s: strings.TrimLeft(r.s, cutset)} }

// TrimRight returns a sub-view of r with all trailing Unicode code points
// contained in cutset removed.
func TrimRight(r RO, cutset string) RO { return RO{s: strings.TrimRight(r.s, cutset)} }

// TrimSpace returns a sub-view of r with all leading and trailing white space
// removed, as defined by Unicode.
func TrimSpace(r RO) RO { return RO{s: strings.TrimSpace(r.s)} }

// TrimPrefix returns r without the provided leading prefix.
func TrimPrefix(r, prefix RO) RO { return RO{s: strings.TrimPrefix(r.s, prefix.s)} }

// TrimSuffix returns r without the provided trailing suffix.
func TrimSuffix(r, suffix RO) RO { return RO{s: strings.TrimSuffix(r.s, suffix.s)} }

// TrimFunc returns a sub-view of r with all leading and trailing Unicode code
// points satisfying f removed.
func TrimFunc(r RO, f func(rune) bool) RO { return RO{s: strings.TrimFunc(r.s, f)} }

// TrimLeftFunc returns a sub-view of r with all leading Unicode code points
// satisfying f removed.
func TrimLeftFunc(r RO, f func(rune) bool) RO { return RO{s: strings.TrimLeftFunc(r.s, f)} }

// TrimRightFunc returns a sub-view of r with all trailing Unicode code points
// satisfying f removed.
func TrimRightFunc(r RO, f func(rune) bool) RO { return RO{s: strings.TrimRightFunc(r.s, f)} }

// DecodeRune unpacks the first UTF-8 encoding in r and returns the rune and
// its width in bytes.
func DecodeRune(r RO) (ru rune, size int) { return utf8.DecodeRuneInString(r.s) }

// DecodeLastRune unpacks the last UTF-8 encoding in r and returns the rune and
// its width in bytes.
func DecodeLastRune(r RO) (ru rune, size int) { return utf8.DecodeLastRuneInString(r.s) }

// FullRune reports whether the bytes in r begin with a full UTF-8 encoding of
// a rune.
func FullRune(r RO) bool { return utf8.FullRuneInString(r.s) }

// RuneCount returns the number of runes in r.
func RuneCount(r RO) int { return utf8.RuneCountInString(r.s) }

// ValidUTF8 reports whether r consists entirely of valid UTF-8-encoded runes.
func ValidUTF8(r RO) bool { return utf8.ValidString(r.s) }
