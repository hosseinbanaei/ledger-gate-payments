package money

import (
	"math"
	"testing"
)

func TestFormat(t *testing.T) {
	for _, tc := range []struct {
		amount   int64
		currency string
		want     string
	}{
		{1234, "USD", "12.34 USD"},
		{-5, "USD", "-0.05 USD"},
		{500, "JPY", "500 JPY"},
		{1, "ETH", "0.000000001 ETH"},
		{math.MinInt64, "JPY", "-9223372036854775808 JPY"},
	} {
		if got := Format(tc.amount, tc.currency); got != tc.want {
			t.Errorf("Format(%d, %s) = %q, want %q", tc.amount, tc.currency, got, tc.want)
		}
	}
}

func TestFee(t *testing.T) {
	for _, tc := range []struct {
		amount int64
		bps    int
		want   int64
	}{
		{10000, 250, 250},
		{39, 250, 0},
		{math.MaxInt64, 250, 230584300921369395},
		{100, 0, 0},
	} {
		if got := Fee(tc.amount, tc.bps); got != tc.want {
			t.Errorf("Fee(%d, %d) = %d, want %d", tc.amount, tc.bps, got, tc.want)
		}
	}
}
