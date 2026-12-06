package domain

import "testing"

func TestCompareGroupCodes(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want int // -1, 0 or 1, normalized sign only
	}{
		{"numeric width: 9 before 10", "M9", "M10", -1},
		{"numeric width: 31 before 310", "M31", "M310", -1},
		{"same prefix and number: equal", "M100", "M100", 0},
		{"leading zeros ignored", "M007", "M7", 0},
		{"letters compared before digits tie", "K3100", "M3100", -1},
		{"plain string order among same-width numbers", "M100", "M101", -1},
		{"shorter prefix sorts first when it's a prefix of the other", "K31", "K310", -1},
		{"differs after equal numeric run", "M007A", "M7B", -1},
		{"empty vs non-empty", "", "A", -1},
		{"both empty", "", "", 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sign(CompareGroupCodes(tc.a, tc.b))
			if got != tc.want {
				t.Errorf("CompareGroupCodes(%q, %q) sign = %d, want %d", tc.a, tc.b, got, tc.want)
			}
			// Comparison must be antisymmetric.
			if gotRev := sign(CompareGroupCodes(tc.b, tc.a)); gotRev != -tc.want {
				t.Errorf("CompareGroupCodes(%q, %q) sign = %d, want %d", tc.b, tc.a, gotRev, -tc.want)
			}
		})
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	default:
		return 0
	}
}
