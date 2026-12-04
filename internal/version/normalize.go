package version

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

// validVersion matches WordPress version strings: digits separated by dots (1-4 parts),
// optionally followed by a Composer-compatible pre-release suffix.
// alpha/beta/a/b/rc/p/pl/patch allow an optional (dotted or bare) numeric qualifier: -beta1, -RC.2
// dev/stable only allow bare or dot-separated numeric qualifier: -dev, -dev.1 (not -dev1)
var validVersion = regexp.MustCompile(`(?i)^\d+(\.\d+){0,3}(-((alpha|beta|a|b|rc|p|pl|patch)(\.?\d+)?|(dev|stable)(\.\d+)?))?$`)

// Normalize converts a WordPress version string to a Composer-compatible form.
// Returns empty string for invalid versions.
func Normalize(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	// Strip leading v/V to match Composer's VersionParser behavior, then trim
	// again so "v 2.1" and " 2.1" both give "2.1" (Normalize must be
	// idempotent: stored keys are normalized again when serialized).
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "trunk") || v == "dev-trunk" {
		return "dev-trunk"
	}
	if !IsValid(v) {
		return ""
	}
	return v
}

// IsValid checks whether a version string is a valid WordPress version.
func IsValid(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	if strings.EqualFold(v, "trunk") || v == "dev-trunk" {
		return true
	}
	return validVersion.MatchString(v)
}

// NormalizeVersions filters and normalizes a version map (version -> download URL),
// returning only entries with valid versions.
//
// When several raw versions normalize to the same key (e.g. "1.0" and "v1.0"),
// the one already in normalized form wins, otherwise the lexically smallest,
// so the chosen download URL doesn't flip between runs.
func NormalizeVersions(versions map[string]string) map[string]string {
	result := make(map[string]string, len(versions))
	chosen := make(map[string]string, len(versions))
	for v, url := range versions {
		normalized := Normalize(v)
		if normalized == "" {
			continue
		}
		if prev, ok := chosen[normalized]; ok && !preferRawVersion(v, prev, normalized) {
			continue
		}
		chosen[normalized] = v
		result[normalized] = url
	}
	return result
}

// preferRawVersion reports whether raw version candidate should win over
// current for the same normalized key.
func preferRawVersion(candidate, current, normalized string) bool {
	if (candidate == normalized) != (current == normalized) {
		return candidate == normalized
	}
	return candidate < current
}

// FilterNewerThan removes stable tagged releases newer than maxVersion. These are
// typically tags pushed to SVN ahead of the published Stable Tag, which Composer
// would otherwise resolve as the latest stable release. Pre-release tags newer
// than maxVersion (e.g. a 4.0.0-beta1 while stable is 3.x) are preserved: Composer
// never auto-selects them for a normal require, so they only reach users who
// explicitly opt in to that stability. dev-trunk is always preserved; an invalid
// maxVersion disables filtering.
func FilterNewerThan(versions map[string]string, maxVersion string) map[string]string {
	max := Normalize(maxVersion)
	if max == "" || max == "dev-trunk" {
		return versions
	}

	result := make(map[string]string, len(versions))
	for v, url := range versions {
		if v == "dev-trunk" || !IsStable(v) || Compare(v, max) <= 0 {
			result[v] = url
		}
	}
	return result
}

// Compare compares two version strings numerically by segment.
// Pre-release suffixes (e.g. -beta1) are compared lexically when
// numeric segments are equal. Returns -1, 0, or 1.
func Compare(a, b string) int {
	aBase, aSuffix := splitSuffix(a)
	bBase, bSuffix := splitSuffix(b)

	aParts := strings.Split(aBase, ".")
	bParts := strings.Split(bBase, ".")
	maxLen := max(len(bParts), len(aParts))
	for i := range maxLen {
		var av, bv int
		if i < len(aParts) {
			av, _ = strconv.Atoi(aParts[i])
		}
		if i < len(bParts) {
			bv, _ = strconv.Atoi(bParts[i])
		}
		if c := cmp.Compare(av, bv); c != 0 {
			return c
		}
	}

	// Same base version — compare suffixes.
	// No suffix (stable) > any suffix (pre-release).
	if aSuffix == "" && bSuffix != "" {
		return 1
	}
	if aSuffix != "" && bSuffix == "" {
		return -1
	}
	return cmp.Compare(strings.ToLower(aSuffix), strings.ToLower(bSuffix))
}

// splitSuffix splits "1.0-beta1" into ("1.0", "beta1").
func splitSuffix(v string) (string, string) {
	if before, after, ok := strings.Cut(v, "-"); ok {
		return before, after
	}
	return v, ""
}

// IsStable returns true if the version has no pre-release suffix.
func IsStable(v string) bool {
	return !strings.Contains(v, "-")
}

// Latest returns the highest stable version from a map of version -> download URL,
// excluding dev-trunk. Falls back to the highest pre-release version if no stable
// versions exist.
func Latest(versions map[string]string) string {
	var latestStable, latestAny string
	for v := range versions {
		if v == "dev-trunk" {
			continue
		}
		if IsStable(v) {
			if latestStable == "" || newerThan(v, latestStable) {
				latestStable = v
			}
		}
		if latestAny == "" || newerThan(v, latestAny) {
			latestAny = v
		}
	}
	if latestStable != "" {
		return latestStable
	}
	return latestAny
}

// newerThan reports whether a sorts after b. Distinct strings that Compare
// treats as equal (1.0 and 1.0.0, -beta1 and -BETA1) are ordered by the
// string itself, so the result doesn't depend on map iteration order.
func newerThan(a, b string) bool {
	if c := Compare(a, b); c != 0 {
		return c > 0
	}
	return a > b
}
