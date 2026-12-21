package versionDowngradeGate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
)

var parseVersionCases = []string{
	"1.2.3", "v1.2.3", "V1", "vv1", "1", "1.2", "v1", "0.0.0",
	"1.2.3-alpha.1", "1.2.3-01", "1.2.3-0", "1.2.3-0a", "1.2.3-", "1-2", "1.2.3-a..b",
	"1.2.3+b.5", "1.2.3+", "1.2.3-rc+x..y", "1.2.3+01", "1.2.3-rc+x.y", "1.2-rc", "1+b",
	"01.002.0003", "18446744073709551616", "18446744073709551615",
	"1.18446744073709551615.0", "1.2.18446744073709551616",
	"", ".", "1.", "1..2", "1.2.3.4", " 1", "1 ", "a.b.c", "v", "-1", "+1",
	"1.2.3-α", "١.٢.٣", "1.2.3-rc.1+build.2-x", "1.2.3--", "1.2.3-+", "1.2.3+-",
	"1.2.3+a+b", "1.2.3-a-b", "1.2.3_4",
	"1.2.3-" + strings.Repeat("a", 250), "1.2.3-" + strings.Repeat("a", 251),
}

func oracle(t testing.TB, s string) (version, bool) {
	t.Helper()
	if !semver.CoerceNewVersion {
		t.Fatal("semver.CoerceNewVersion is no longer true; the oracle changed")
	}
	v, err := semver.NewVersion(s)
	if err != nil {
		return version{}, false
	}
	c, err := semver.NewVersion(fmt.Sprintf("%d.%d.%d", v.Major(), v.Minor(), v.Patch()))
	if err != nil {
		t.Fatalf("oracle could not reparse %q: %v", s, err)
	}
	return version{c.Major(), c.Minor(), c.Patch()}, true
}

func TestParseVersionMatchesMasterminds(t *testing.T) {
	var accepted []version
	for _, s := range parseVersionCases {
		got, ok := parseVersion(s)
		want, wantOK := oracle(t, s)
		if ok != wantOK || got != want {
			t.Errorf("parseVersion(%q) = %v,%v; Masterminds = %v,%v", s, got, ok, want, wantOK)
		}
		if ok {
			accepted = append(accepted, got)
		}
	}
	for _, a := range accepted {
		for _, b := range accepted {
			sa, errA := semver.NewVersion(fmt.Sprintf("%d.%d.%d", a.major, a.minor, a.patch))
			sb, errB := semver.NewVersion(fmt.Sprintf("%d.%d.%d", b.major, b.minor, b.patch))
			if errA != nil || errB != nil {
				t.Fatalf("oracle rejected %v or %v: %v %v", a, b, errA, errB)
			}
			if a.LessThan(b) != sa.LessThan(sb) {
				t.Errorf("%v.LessThan(%v) = %v, Masterminds %v", a, b, a.LessThan(b), sa.LessThan(sb))
			}
		}
	}
}

func FuzzParseVersionMatchesMasterminds(f *testing.F) {
	for _, s := range parseVersionCases {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, ok := parseVersion(s)
		want, wantOK := oracle(t, s)
		if ok != wantOK || got != want {
			t.Errorf("parseVersion(%q) = %v,%v; Masterminds = %v,%v", s, got, ok, want, wantOK)
		}
	})
}
