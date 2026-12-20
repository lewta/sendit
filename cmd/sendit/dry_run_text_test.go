package main

import "testing"

func TestDryRunText(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"https://example.test/café", "https://example.test/café"},
		{"first\tsecond\nthird", `first\tsecond\nthird`},
		{string([]byte{0xff}), `\xff`},
	} {
		if got := dryRunText(tc.value); got != tc.want {
			t.Errorf("dryRunText(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
}
