package handlers

import "testing"

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.1.100", "2.1.55", 1},
		{"2.1.55", "2.1.100", -1},
		{"2.1.55", "2.1.55", 0},
		{"v2.2.0", "2.1.99", 1},
		{"2.1", "2.1.0", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}
