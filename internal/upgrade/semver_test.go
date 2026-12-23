package upgrade

import (
	"errors"
	"testing"
)

func TestParseSemVer(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantErr    bool
		major      int
		minor      int
		patch      int
		prerelease string
		stable     bool
		tag        string
		canonical  string
	}{
		{
			name:      "prefixed stable",
			raw:       "v2.4.0",
			major:     2,
			minor:     4,
			patch:     0,
			stable:    true,
			tag:       "v2.4.0",
			canonical: "2.4.0",
		},
		{
			name:      "bare stable",
			raw:       "2.4.1",
			major:     2,
			minor:     4,
			patch:     1,
			stable:    true,
			tag:       "v2.4.1",
			canonical: "2.4.1",
		},
		{
			name:       "dev prerelease",
			raw:        "2.0.0-dev",
			major:      2,
			minor:      0,
			patch:      0,
			prerelease: "dev",
			stable:     false,
			tag:        "v2.0.0-dev",
			canonical:  "2.0.0-dev",
		},
		{
			name:       "prefixed rc prerelease",
			raw:        "v2.5.0-rc.1",
			major:      2,
			minor:      5,
			patch:      0,
			prerelease: "rc.1",
			stable:     false,
			tag:        "v2.5.0-rc.1",
			canonical:  "2.5.0-rc.1",
		},
		{name: "empty", raw: "", wantErr: true},
		{name: "missing patch", raw: "v2.4", wantErr: true},
		{name: "non-numeric", raw: "v2.x.0", wantErr: true},
		{name: "leading zeros", raw: "v02.4.0", wantErr: true},
		{name: "garbage", raw: "latest", wantErr: true},
		{name: "double v prefix", raw: "vv2.4.0", wantErr: true},
		{name: "empty prerelease", raw: "v2.4.0-", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSemVer(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseSemVer(%q) = %+v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSemVer(%q) unexpected error: %v", tc.raw, err)
			}
			if got.Major != tc.major || got.Minor != tc.minor || got.Patch != tc.patch {
				t.Fatalf("ParseSemVer(%q) version = %d.%d.%d, want %d.%d.%d",
					tc.raw, got.Major, got.Minor, got.Patch, tc.major, tc.minor, tc.patch)
			}
			if got.Prerelease != tc.prerelease {
				t.Fatalf("ParseSemVer(%q).Prerelease = %q, want %q", tc.raw, got.Prerelease, tc.prerelease)
			}
			if got.IsStable() != tc.stable {
				t.Fatalf("ParseSemVer(%q).IsStable() = %v, want %v", tc.raw, got.IsStable(), tc.stable)
			}
			if got.Tag() != tc.tag {
				t.Fatalf("ParseSemVer(%q).Tag() = %q, want %q", tc.raw, got.Tag(), tc.tag)
			}
			if got.Canonical() != tc.canonical {
				t.Fatalf("ParseSemVer(%q).Canonical() = %q, want %q", tc.raw, got.Canonical(), tc.canonical)
			}
		})
	}
}

func TestParseStrictVersion(t *testing.T) {
	valid := []string{"v0.0.0", "v0.1.0", "v2.4.0", "v10.20.30"}
	for _, raw := range valid {
		t.Run("valid_"+raw, func(t *testing.T) {
			got, err := ParseStrictVersion(raw)
			if err != nil {
				t.Fatalf("ParseStrictVersion(%q) unexpected error: %v", raw, err)
			}
			if got.Tag() != raw {
				t.Fatalf("ParseStrictVersion(%q).Tag() = %q, want %q", raw, got.Tag(), raw)
			}
			if !got.IsStable() {
				t.Fatalf("ParseStrictVersion(%q).IsStable() = false, want true", raw)
			}
		})
	}

	invalid := []string{
		"",
		"2.4.0",
		"v02.4.0",
		"v2.04.0",
		"v2.4.00",
		"v2.4",
		"v2.4.0-rc.1",
		"v2.4.0+build.1",
		"v2.4.0 ",
		" v2.4.0",
		"latest",
	}
	for _, raw := range invalid {
		t.Run("invalid_"+raw, func(t *testing.T) {
			_, err := ParseStrictVersion(raw)
			if !errors.Is(err, ErrInvalidVersion) {
				t.Fatalf("ParseStrictVersion(%q) err = %v, want ErrInvalidVersion", raw, err)
			}
		})
	}
}

func TestSemVerCompare(t *testing.T) {
	v200Dev, err := ParseSemVer("2.0.0-dev")
	if err != nil {
		t.Fatalf("ParseSemVer: %v", err)
	}
	v200, err := ParseSemVer("v2.0.0")
	if err != nil {
		t.Fatalf("ParseSemVer: %v", err)
	}
	v210, err := ParseSemVer("v2.1.0")
	if err != nil {
		t.Fatalf("ParseSemVer: %v", err)
	}

	if v200Dev.Compare(v200) >= 0 {
		t.Fatalf("expected 2.0.0-dev < v2.0.0")
	}
	if v200.Compare(v200Dev) <= 0 {
		t.Fatalf("expected v2.0.0 > 2.0.0-dev")
	}
	if v200.Compare(v200) != 0 {
		t.Fatalf("expected v2.0.0 == v2.0.0")
	}
	if v200.Compare(v210) >= 0 {
		t.Fatalf("expected v2.0.0 < v2.1.0")
	}
}

func TestEvaluateVersionTruthTable(t *testing.T) {
	target, err := ParseStrictVersion("v2.4.0")
	if err != nil {
		t.Fatalf("ParseStrictVersion: %v", err)
	}

	tests := []struct {
		name           string
		current        string
		force          bool
		explicitTarget bool
		wantAction     string
	}{
		{"equal default", "v2.4.0", false, false, "up_to_date"},
		{"equal explicit", "v2.4.0", false, true, "up_to_date"},
		{"equal force", "v2.4.0", true, false, "force_reinstall"},
		{"equal force explicit", "v2.4.0", true, true, "force_reinstall"},
		{"older default", "v2.3.0", false, false, "upgrade"},
		{"older explicit", "v2.3.0", false, true, "upgrade"},
		{"older force", "v2.3.0", true, false, "upgrade"},
		{"older force explicit", "v2.3.0", true, true, "upgrade"},
		{"dev string upgrades", "2.0.0-dev", false, false, "upgrade"},
		{"unparseable string upgrades", "dev-local", false, false, "upgrade"},
		{"empty string upgrades", "", false, false, "upgrade"},
		{"newer default no silent downgrade", "v2.5.0", false, false, "up_to_date"},
		{"newer explicit downgrades", "v2.5.0", false, true, "downgrade"},
		{"newer force downgrades", "v2.5.0", true, false, "downgrade"},
		{"newer force explicit downgrades", "v2.5.0", true, true, "downgrade"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := EvaluateVersion(tc.current, target, tc.force, tc.explicitTarget)
			if string(dec.Action) != tc.wantAction {
				t.Fatalf("EvaluateVersion(%q, %s, force=%v, explicit=%v).Action = %q, want %q",
					tc.current, target.Tag(), tc.force, tc.explicitTarget, dec.Action, tc.wantAction)
			}
		})
	}
}
