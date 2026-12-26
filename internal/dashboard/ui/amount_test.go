package ui

import "testing"

func TestParseAmount(t *testing.T) {
	for _, tc := range []struct {
		raw, currency string
		want          int64 // 0 means rejected
	}{
		{"12.34", "USD", 1234}, {"12", "USD", 1200}, {"0.5", "USD", 50}, {"500", "JPY", 500},
		{"0.000000001", "ETH", 1}, {"1.234", "USD", 0}, {"1.5", "JPY", 0}, {"-1", "USD", 0},
		{"", "USD", 0}, {".5", "USD", 0}, {"1e3", "USD", 0}, {"99999999999999999999", "USD", 0},
	} {
		got, err := ParseAmount(tc.raw, tc.currency)
		if got != tc.want || (err == nil) != (tc.want != 0) {
			t.Errorf("ParseAmount(%q, %s) = %d, %v", tc.raw, tc.currency, got, err)
		}
	}
}
