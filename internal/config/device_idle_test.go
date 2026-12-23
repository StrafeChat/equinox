package config

import "testing"

func TestDeviceIdleDays(t *testing.T) {
	for in, want := range map[int]int{-1: 0, 0: 0, 1: 30, 9: 30, 30: 30, 90: 90, 365: 365} {
		if got := deviceIdleDays(in); got != want {
			t.Errorf("deviceIdleDays(%d) = %d, want %d", in, got, want)
		}
	}
}
