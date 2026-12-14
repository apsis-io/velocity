package mem

import (
	"errors"
	"strconv"
	"strings"
)

// sanitizeNumError clones NumError.Num so an error returned from parsing a
// []byte-backed RO never retains an aliasing Go string.
func sanitizeNumError(err error) error {
	if err == nil {
		return nil
	}

	var ne *strconv.NumError
	if errors.As(err, &ne) {
		ne.Num = strings.Clone(ne.Num)
	}

	return err
}

// ParseInt interprets r in the given base and bit size, matching
// strconv.ParseInt without allocating on the success path.
func ParseInt(r RO, base, bitSize int) (int64, error) {
	v, err := strconv.ParseInt(r.s, base, bitSize)
	return v, sanitizeNumError(err)
}

// ParseUint interprets r as an unsigned integer in the given base and bit
// size, matching strconv.ParseUint without allocating on the success path.
func ParseUint(r RO, base, bitSize int) (uint64, error) {
	v, err := strconv.ParseUint(r.s, base, bitSize)
	return v, sanitizeNumError(err)
}

// ParseFloat converts r to a floating-point number with the precision
// specified by bitSize, matching strconv.ParseFloat without allocating on the
// success path.
func ParseFloat(r RO, bitSize int) (float64, error) {
	v, err := strconv.ParseFloat(r.s, bitSize)
	return v, sanitizeNumError(err)
}

// ParseBool returns the boolean value represented by r, matching
// strconv.ParseBool without allocating on the success path.
func ParseBool(r RO) (bool, error) {
	v, err := strconv.ParseBool(r.s)
	return v, sanitizeNumError(err)
}
