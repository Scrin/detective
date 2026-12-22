package agent

import (
	"math"
	"testing"
)

// TestNumber: a number the LLM reads keeps its size, in digits the verifier can match.
func TestNumber(t *testing.T) {
	for _, tc := range []struct {
		v    float64
		want string
	}{
		{0, "0"},
		{1, "1"},
		{-3, "-3"},
		{1200, "1200"},
		{987654321, "987654321"},
		{0.5, "0.5"},
		{0.123456, "0.1235"},
		{100.5, "100.5"},
		{0.00001234, "0.00001234"},
		// Rounded to a whole number that ends in zeros.
		{20.001, "20"},
		{99.996, "100"},
		{1200.25, "1200"},
		{-1200.25, "-1200"},
		{123456.7, "123500"},
		{1e9, "1000000000"},
		{23480123456, "23480000000"},
		{1.2e11, "120000000000"},
		{1e20, "1e+20"},
		{3e-10, "3e-10"},
		{math.Inf(1), "+Inf"},
		{math.NaN(), "NaN"},
	} {
		if got := number(tc.v); got != tc.want {
			t.Errorf("number(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
	gb := quantity{n: 23.48, unit: "GB"}
	if ns := numbers(number(23480123456)); len(ns) != 1 || !matches(gb, ns[0]) {
		t.Errorf("the verifier reads %v, and doesn't find 23.48 GB there", ns)
	}
}
