package versionDowngradeGate

import "strconv"

// maxVersionLen matches github.com/Masterminds/semver/v3's MaxVersionLen.
const maxVersionLen = 256

// version is a (major, minor, patch) triple stripped of prerelease and build
// metadata. It replaces github.com/Masterminds/semver/v3 here so the module
// leaves the release CLI's link set (#4278).
type version struct{ major, minor, patch uint64 }

func (v version) Major() uint64 { return v.major }
func (v version) Minor() uint64 { return v.minor }
func (v version) Patch() uint64 { return v.patch }

// LessThan compares lexicographically on (major, minor, patch).
func (v version) LessThan(o version) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

// parseVersion accepts what Masterminds semver v3.5.0's NewVersion accepts
// with its default CoerceNewVersion=true (the loose form):
//
//	^v?N(\.N)?(\.N)?(-ID(\.ID)*)?(\+ID(\.ID)*)?$  with ID = [0-9A-Za-z-]+
//
// Leading zeros are allowed in N; an all-digit prerelease identifier with a
// leading zero is rejected; each N must fit in uint64.
func parseVersion(s string) (version, bool) {
	if len(s) > maxVersionLen {
		return version{}, false
	}
	i := 0
	if i < len(s) && s[i] == 'v' {
		i++
	}
	var nums [3]uint64
	for n := 0; n < len(nums); n++ {
		if n > 0 {
			if i >= len(s) || s[i] != '.' {
				break
			}
			i++
		}
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return version{}, false
		}
		u, err := strconv.ParseUint(s[start:i], 10, 64)
		if err != nil {
			return version{}, false
		}
		nums[n] = u
	}
	if i < len(s) && s[i] == '-' {
		end := identEnd(s, i+1)
		if !validIdents(s[i+1:end], true) {
			return version{}, false
		}
		i = end
	}
	if i < len(s) && s[i] == '+' {
		end := identEnd(s, i+1)
		if !validIdents(s[i+1:end], false) {
			return version{}, false
		}
		i = end
	}
	if i != len(s) {
		return version{}, false
	}
	return version{nums[0], nums[1], nums[2]}, true
}

// identEnd returns the index after the run of [0-9A-Za-z.-] starting at i.
func identEnd(s string, i int) int {
	for i < len(s) && (isIdentChar(s[i]) || s[i] == '.') {
		i++
	}
	return i
}

func isIdentChar(c byte) bool {
	return c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// validIdents reports whether s is one or more dot-separated non-empty
// identifiers; for prerelease, numeric identifiers may not have leading zeros.
func validIdents(s string, prerelease bool) bool {
	if s == "" {
		return false
	}
	start := 0
	for j := 0; j <= len(s); j++ {
		if j < len(s) && s[j] != '.' {
			continue
		}
		id := s[start:j]
		if id == "" {
			return false
		}
		if prerelease && len(id) > 1 && id[0] == '0' && allDigits(id) {
			return false
		}
		start = j + 1
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
