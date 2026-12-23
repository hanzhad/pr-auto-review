package upgrade

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	strictVersionRe = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	semVerRe        = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
)

type SemVer struct {
	Major, Minor, Patch int
	Prerelease, Raw     string
}

func ParseSemVer(raw string) (SemVer, error) {
	m := semVerRe.FindStringSubmatch(raw)
	if m == nil {
		return SemVer{}, wrapErr(ErrInvalidVersion, fmt.Sprintf("invalid semver %q", raw), nil)
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	return SemVer{maj, min, pat, m[4], raw}, nil
}
func ParseStrictVersion(raw string) (SemVer, error) {
	if !strictVersionRe.MatchString(raw) {
		return SemVer{}, wrapErr(ErrInvalidVersion, fmt.Sprintf("version %q must match vX.Y.Z", raw), nil)
	}
	return ParseSemVer(raw)
}
func (v SemVer) IsStable() bool { return v.Prerelease == "" }
func (v SemVer) Tag() string    { return "v" + v.Canonical() }
func (v SemVer) Canonical() string {
	if v.Prerelease != "" {
		return fmt.Sprintf("%d.%d.%d-%s", v.Major, v.Minor, v.Patch, v.Prerelease)
	}
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}
func (v SemVer) Compare(o SemVer) int {
	if c := cmp.Or(cmp.Compare(v.Major, o.Major), cmp.Compare(v.Minor, o.Minor), cmp.Compare(v.Patch, o.Patch)); c != 0 {
		return c
	}
	if v.Prerelease == o.Prerelease {
		return 0
	}
	if v.Prerelease == "" || o.Prerelease == "" {
		return map[bool]int{true: 1, false: -1}[v.Prerelease == ""]
	}
	pa, pb := strings.Split(v.Prerelease, "."), strings.Split(o.Prerelease, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		if ea == nil && eb == nil {
			return cmp.Compare(na, nb)
		}
		if ea == nil || eb == nil {
			return map[bool]int{true: -1, false: 1}[ea == nil]
		}
		return cmp.Compare(pa[i], pb[i])
	}
	return cmp.Compare(len(pa), len(pb))
}

type VersionAction string

const (
	ActionUpToDate, ActionUpgrade, ActionDowngrade, ActionForceReinstall VersionAction = "up_to_date", "upgrade", "downgrade", "force_reinstall"
)

type VersionDecision struct {
	Action                  VersionAction
	Current, Target, Reason string
}

func EvaluateVersion(curRaw string, target SemVer, force, explicit bool) VersionDecision {
	cur, err := ParseSemVer(strings.TrimSpace(curRaw))
	act, rsn := ActionUpToDate, "already at target version"
	switch c := cur.Compare(target); {
	case err != nil:
		act, rsn = ActionUpgrade, "unparseable current version"
	case c == 0 && force:
		act, rsn = ActionForceReinstall, "force reinstall requested"
	case c < 0:
		act, rsn = ActionUpgrade, "target is newer"
	case c > 0 && (explicit || force):
		act, rsn = ActionDowngrade, "explicit or forced downgrade"
	case c > 0:
		act, rsn = ActionUpToDate, "current version is newer than latest"
	}
	return VersionDecision{act, curRaw, target.Tag(), rsn}
}
