package ui

import (
	"strconv"
	"strings"

	"ledgergate/internal/money"
	"ledgergate/internal/payment"
)

// ParseAmount converts "12.34" into minor units without floating point arithmetic.
func ParseAmount(raw, currency string) (int64, error) {
	bad := &payment.Error{Code: "invalid_request", Message: "Enter a positive amount with no more decimals than the currency has."}
	if !money.Supported(currency) {
		return 0, &payment.Error{Code: "invalid_request", Message: "unsupported currency"}
	}
	// The formatted form of one unit reveals the number of decimal places.
	sample, _, _ := strings.Cut(money.Format(0, currency), " ")
	_, zeros, _ := strings.Cut(sample, ".")
	whole, fraction, _ := strings.Cut(strings.TrimSpace(raw), ".")
	if len(fraction) > len(zeros) {
		return 0, bad
	}
	n, err := strconv.ParseUint(whole+fraction+zeros[len(fraction):], 10, 63)
	if err != nil || n == 0 || whole == "" {
		return 0, bad
	}
	return int64(n), nil
}
