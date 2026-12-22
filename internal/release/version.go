package release

import (
	"errors"
	"strconv"
	"strings"
)

// MaxVersionPart is the largest value of one part of a release version.
// Windows Installer compares only the first three fields of ProductVersion
// (major and minor at most 255, build at most 65535), and a release is built
// with CRYO_MSI_VERSION (ADR 0041 decision 8); the wider cap here only bounds
// parsing, the MSI build enforces its own limits.
const MaxVersionPart = 99999

// Version is a release version X.Y.Z (ADR 0041 decision 8).
type Version struct {
	Major, Minor, Patch int
}

// errNotRelease is the one error ParseVersion returns: the string is not a
// release version. It never repeats the input.
var errNotRelease = errors.New("not a release version (want X.Y.Z, each part 0-99999 without leading zeros)")

// ParseVersion parses a strict release version: three decimal parts separated
// by dots, each 0 to MaxVersionPart, no leading zeros ("0" itself is fine), no
// "v" prefix, no pre-release or build suffix, no surrounding space. A
// development build string ("dev", "v0.3.0-12-gabc", "0.0.0.217") is not a
// release.
func ParseVersion(s string) (Version, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, errNotRelease
	}
	var n [3]int
	for i, p := range parts {
		v, ok := versionPart(p)
		if !ok {
			return Version{}, errNotRelease
		}
		n[i] = v
	}
	return Version{Major: n[0], Minor: n[1], Patch: n[2]}, nil
}

// versionPart parses one part: 1 to 5 ASCII digits, no leading zero.
func versionPart(p string) (int, bool) {
	if p == "" || len(p) > len(strconv.Itoa(MaxVersionPart)) {
		return 0, false
	}
	if len(p) > 1 && p[0] == '0' {
		return 0, false
	}
	v := 0
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, false
		}
		v = v*10 + int(p[i]-'0')
	}
	return v, v <= MaxVersionPart
}

// IsRelease reports whether s is a release version (ParseVersion succeeds).
// An agent whose own version is not a release does not update itself.
func IsRelease(s string) bool {
	_, err := ParseVersion(s)
	return err == nil
}

// String renders the version as X.Y.Z.
func (v Version) String() string {
	return strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
}

// Compare returns -1 when a is older than b, 0 when they are equal and +1 when
// a is newer, comparing major, then minor, then patch.
func Compare(a, b Version) int {
	for _, d := range [3]int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		switch {
		case d < 0:
			return -1
		case d > 0:
			return 1
		}
	}
	return 0
}
