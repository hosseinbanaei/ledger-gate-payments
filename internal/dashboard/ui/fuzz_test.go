package ui

import (
	"strings"
	"testing"

	"ledgergate/internal/money"
)

// Any accepted input is a positive amount that formats and parses back to itself.
func FuzzParseAmount(f *testing.F) {
	for _, seed := range []string{"1", "12.34", "0.000000001", "9223372036854775807", "-1", "1e9", " 5 ", "."} {
		f.Add(seed, "USD")
		f.Add(seed, "ETH")
	}
	f.Fuzz(func(t *testing.T, raw, currency string) {
		n, err := ParseAmount(raw, currency)
		if err != nil {
			return
		}
		formatted, _, _ := strings.Cut(money.Format(n, currency), " ")
		if again, err := ParseAmount(formatted, currency); n <= 0 || err != nil || again != n {
			t.Fatalf("%q %s: %d, then %d (%v)", raw, currency, n, again, err)
		}
	})
}
