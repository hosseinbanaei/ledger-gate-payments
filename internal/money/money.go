// Package money handles amounts as integers in a currency's minor unit.
package money

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"
)

// exponents maps each supported currency to its number of decimal places.
// ETH is accounted in gwei (9 places) so that amounts fit in 64 bits.
var exponents = map[string]int{"USD": 2, "EUR": 2, "GBP": 2, "JPY": 0, "ETH": 9}

// Max is the largest amount accepted for a single payment.
const Max int64 = 1_000_000_000_000

func Supported(currency string) bool {
	_, ok := exponents[currency]
	return ok
}

// Format renders a minor-unit amount, for example Format(-1234, "USD") is "-12.34 USD".
func Format(amount int64, currency string) string {
	exp := exponents[currency]
	digits := strconv.FormatUint(abs(amount), 10)
	if exp > 0 {
		if len(digits) <= exp {
			digits = strings.Repeat("0", exp-len(digits)+1) + digits
		}
		digits = digits[:len(digits)-exp] + "." + digits[len(digits)-exp:]
	}
	if amount < 0 {
		digits = "-" + digits
	}
	return fmt.Sprintf("%s %s", digits, currency)
}

// Fee returns amount*basisPoints/10000 rounded down, without intermediate overflow.
func Fee(amount int64, basisPoints int) int64 {
	if amount <= 0 || basisPoints <= 0 || basisPoints >= 10000 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(amount), uint64(basisPoints))
	q, _ := bits.Div64(hi, lo, 10000)
	return int64(q)
}

func abs(v int64) uint64 {
	if v < 0 {
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}
