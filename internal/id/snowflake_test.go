package id

import (
	"errors"
	"testing"
)

func TestAuthoritativeSourceFailureDoesNotFallBack(t *testing.T) {
	defer Init(0)
	SetSource(func() (int64, error) { return 0, errors.New("ownership lost") })
	defer func() {
		if recover() == nil {
			t.Fatal("a failed authoritative allocation issued a local ID")
		}
	}()
	Next()
}
