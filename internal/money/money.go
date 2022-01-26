// Package money checks for overflow when adding or multiplying amounts in minor units.
package money

import (
	"errors"
	"fmt"
	"math/bits"
)

var ErrOverflow = errors.New("amount overflows int64 minor units")

// scales gives the decimal places for each currency. This pilot uses only CAD.
var scales = map[string]int{"CAD": 2}

func Known(currency string) bool { _, ok := scales[currency]; return ok }

// Validate accepts only positive amounts in a known currency.
func Validate(currency string, minor int64) error {
	if !Known(currency) {
		return fmt.Errorf("unknown currency %q", currency)
	}
	if minor <= 0 {
		return errors.New("amount_minor must be a positive integer")
	}
	return nil
}

func Add(a, b int64) (int64, error) {
	c := a + b
	if (c > a) != (b > 0) {
		return 0, ErrOverflow
	}
	return c, nil
}

// Mul multiplies two non-negative values.
func Mul(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, errors.New("negative factor")
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi != 0 || lo > 1<<63-1 {
		return 0, ErrOverflow
	}
	return int64(lo), nil
}

// Format turns minor units into a display amount, such as CAD 1.25.
func Format(currency string, minor int64) string {
	scale := scales[currency]
	sign, u := "", uint64(minor)
	if minor < 0 {
		sign, u = "-", -u
	}
	s := fmt.Sprintf("%0*d", scale+1, u)
	if scale > 0 {
		s = s[:len(s)-scale] + "." + s[len(s)-scale:]
	}
	return currency + " " + sign + s
}
