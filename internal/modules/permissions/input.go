package permissions

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

// LegacyMask is the part of a permission mask a client doing 32-bit bitwise maths can hold:
// bits 0-30. Bit 31 is such a client's sign bit and everything above it is dropped by its
// `&`/`|`, so a mask it writes back is only trustworthy in these bits.
const LegacyMask int64 = 1<<31 - 1

// MaxWire is the exclusive upper bound of a permission value on the wire: a JSON number a
// JavaScript client parses is exact below 2^53, so no mask may reach it.
const MaxWire int64 = 1 << 53

// ErrUnknownBits is a string-form permission value naming a bit this instance does not
// define, a negative value, or one at or above 2^53. Handlers answer it as
// 400 {"code": "unknown_permission_bits"}.
var ErrUnknownBits = errors.New("unknown permission bits")

// ErrInvalidInput is a permission value that is neither a decimal string nor an integer.
var ErrInvalidInput = errors.New("invalid permission value")

// Input is a permission mask as a client writes it (a role's permissions, a room override's
// allow or deny, an OAuth2 bot install's permissions). It accepts two forms:
//
//   - a decimal string ("6442450944"): the full value, every bit. It must be >= 0, < 2^53 and
//     name only bits this instance defines (ErrUnknownBits otherwise);
//   - a JSON number: the legacy form from a client whose bitwise maths is 32-bit. Only its low
//     31 bits are taken (which also repairs a negative int32 such a client produced from bit
//     31), and the stored value's bits 31 and up are kept (Resolve).
//
// Responses keep sending numbers (exact below 2^53): an old client reads its own bits from
// them correctly; it is only its writes that cannot be trusted above bit 30. This is
// Discord's API v8 move (permissions as strings) without breaking any reader.
type Input struct {
	// Value is the full value of a string, or the low 31 bits of a number.
	Value int64
	// Legacy is set when the value came as a JSON number.
	Legacy bool
}

// Full is a string-form (full) value.
func Full(v int64) Input { return Input{Value: v} }

// Legacy is a number-form value: only its low 31 bits count.
func Legacy(v int64) Input { return Input{Value: v & LegacyMask, Legacy: true} }

// Resolve is the mask to store, given the value stored now (0 on a create): a full value
// as given, a legacy one in bits 0-30 with the stored value's bits 31 and up kept.
func (in Input) Resolve(stored int64) int64 {
	if in.Legacy {
		return in.Value&LegacyMask | stored&^LegacyMask
	}
	return in.Value
}

// UnmarshalJSON accepts a decimal string (full) or a JSON number (legacy). null leaves the
// zero value (a full 0).
func (in *Input) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*in = Input{}
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return ErrInvalidInput
		}
		v, err := ParseFull(s)
		if err != nil {
			return err
		}
		*in = Full(v)
		return nil
	}
	v, err := parseNumber(string(b))
	if err != nil {
		return err
	}
	*in = Legacy(v)
	return nil
}

// MarshalJSON writes the form it was read in: a string for a full value, a number for a
// legacy one, so a forwarded write means at the origin what it meant here.
func (in Input) MarshalJSON() ([]byte, error) {
	if in.Legacy {
		return []byte(strconv.FormatInt(in.Value&LegacyMask, 10)), nil
	}
	return json.Marshal(strconv.FormatInt(in.Value, 10))
}

// ParseFull parses a string-form permission value with the full-value rules.
func ParseFull(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, ErrInvalidInput
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, ErrUnknownBits
		}
		return 0, ErrInvalidInput
	}
	if err := CheckKnown(v); err != nil {
		return 0, err
	}
	return v, nil
}

// CheckKnown is ErrUnknownBits for a negative value, one at or above 2^53, or one naming a
// bit this instance does not define.
func CheckKnown(v int64) error {
	if v < 0 || v >= MaxWire || v&^AllSpace != 0 {
		return ErrUnknownBits
	}
	return nil
}

// parseNumber reads a JSON number as an int64: an integer literal, or a float literal with
// no fractional part (1e9, 5.0). Anything else is ErrInvalidInput. A value outside int64
// wraps to its low 64 bits, which the legacy rule then cuts to 31.
func parseNumber(s string) (int64, error) {
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, ErrInvalidInput
	}
	if f >= -(1<<63) && f < 1<<63 {
		return int64(f), nil
	}
	return 0, ErrInvalidInput
}

// IsInputError reports whether err came from decoding an Input (so a handler answers it as
// a 400 with a code rather than "invalid JSON").
func IsInputError(err error) bool {
	return errors.Is(err, ErrUnknownBits) || errors.Is(err, ErrInvalidInput)
}
