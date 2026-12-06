package domain

// CompareGroupCodes orders group codes "naturally": runs of letters are
// compared as text, runs of digits are compared by numeric value. This
// keeps M9 before M10 and M31 before M310, which plain string ordering
// (used previously) gets wrong once codes have a different number of
// digits.
//
// It returns a negative number if a sorts before b, zero if they are
// equivalent, and a positive number if a sorts after b.
func CompareGroupCodes(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isASCIIDigit(a[i]) && isASCIIDigit(b[j]) {
			aStart, bStart := i, j
			for i < len(a) && isASCIIDigit(a[i]) {
				i++
			}
			for j < len(b) && isASCIIDigit(b[j]) {
				j++
			}
			if cmp := compareDigitRuns(a[aStart:i], b[bStart:j]); cmp != 0 {
				return cmp
			}
			continue
		}
		if a[i] != b[j] {
			if a[i] < b[j] {
				return -1
			}
			return 1
		}
		i++
		j++
	}
	switch {
	case i < len(a):
		return 1
	case j < len(b):
		return -1
	default:
		return 0
	}
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// compareDigitRuns compares two runs of digits by numeric value, ignoring
// leading zeros, so "007" and "7" are equal.
func compareDigitRuns(a, b string) int {
	a = trimLeadingZeros(a)
	b = trimLeadingZeros(b)
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func trimLeadingZeros(s string) string {
	i := 0
	for i < len(s)-1 && s[i] == '0' {
		i++
	}
	return s[i:]
}
