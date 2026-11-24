// Package version parses and orders Istando versions: MAJOR.MINOR.PATCH with an
// optional -SNAPSHOT qualifier, compared numerically part by part.
package version

import (
	"fmt"
	"strconv"
	"strings"
)

// V is a parsed version. It is stored as integer columns, never compared as
// a string.
type V struct {
	Major, Minor, Patch int64
	Snapshot            bool
}

const snapshotSuffix = "-SNAPSHOT"

// Parse accepts exactly MAJOR.MINOR.PATCH or MAJOR.MINOR.PATCH-SNAPSHOT.
// Parts are non-negative integers without leading zeros.
func Parse(s string) (V, error) {
	var v V
	body, snap := strings.CutSuffix(s, snapshotSuffix)
	v.Snapshot = snap
	parts := strings.Split(body, ".")
	if len(parts) != 3 {
		return V{}, fmt.Errorf("version %q: want MAJOR.MINOR.PATCH[-SNAPSHOT]", s)
	}
	nums := [3]*int64{&v.Major, &v.Minor, &v.Patch}
	for i, p := range parts {
		n, err := parsePart(p)
		if err != nil {
			return V{}, fmt.Errorf("version %q: %w", s, err)
		}
		*nums[i] = n
	}
	return v, nil
}

// parsePart parses one numeric part: digits only, no sign, no leading zero.
func parsePart(p string) (int64, error) {
	if p == "" {
		return 0, fmt.Errorf("empty part")
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("part %q is not a number", p)
		}
	}
	if len(p) > 1 && p[0] == '0' {
		return 0, fmt.Errorf("part %q has a leading zero", p)
	}
	n, err := strconv.ParseInt(p, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("part %q is out of range", p)
	}
	return n, nil
}

func (v V) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Snapshot {
		s += snapshotSuffix
	}
	return s
}

// Release returns the release that promoting v would create.
func (v V) Release() V { v.Snapshot = false; return v }

// Compare returns -1, 0 or +1. A SNAPSHOT sorts just below its release:
// 1.2.3-SNAPSHOT < 1.2.3 < 1.2.4-SNAPSHOT.
func Compare(a, b V) int {
	for _, d := range [3][2]int64{{a.Major, b.Major}, {a.Minor, b.Minor}, {a.Patch, b.Patch}} {
		switch {
		case d[0] < d[1]:
			return -1
		case d[0] > d[1]:
			return 1
		}
	}
	switch {
	case a.Snapshot == b.Snapshot:
		return 0
	case a.Snapshot:
		return -1
	default:
		return 1
	}
}
