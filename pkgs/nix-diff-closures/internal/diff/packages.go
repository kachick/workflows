package diff

import (
	"strings"
)

// Package represents an updated or newly added package in a closure diff.
type Package struct {
	Name    string
	Version string
}

// ExtractPackageChanges parses normalized nix store diff-closures text and
// returns the lists of packages before and after the update.
//
// Packages with only size changes, deletions (-> ∅), or missing versions (ε) are handled appropriately.
func ExtractPackageChanges(diffText string) (before []Package, after []Package) {
	seenBefore := make(map[string]bool)
	seenAfter := make(map[string]bool)

	lines := strings.SplitSeq(diffText, "\n")
	for line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		rawPkgName, rawRest, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}

		pkgName := strings.TrimSpace(rawPkgName)
		rest := strings.TrimSpace(rawRest)

		// Arrow can be "→" (\u2192) or ASCII "->"
		arrowIdx := strings.Index(rest, "→")
		arrowLen := len("→")
		if arrowIdx == -1 {
			arrowIdx = strings.Index(rest, "->")
			arrowLen = len("->")
		}
		if arrowIdx == -1 {
			// Size-only change line (e.g. "bluez-qt: +12.6 KiB")
			continue
		}

		beforePart := strings.TrimSpace(rest[:arrowIdx])
		afterPart := strings.TrimSpace(rest[arrowIdx+arrowLen:])

		for _, v := range parseVersions(beforePart) {
			key := pkgName + "@" + v
			if !seenBefore[key] {
				seenBefore[key] = true
				before = append(before, Package{
					Name:    pkgName,
					Version: v,
				})
			}
		}

		for _, v := range parseVersions(afterPart) {
			key := pkgName + "@" + v
			if !seenAfter[key] {
				seenAfter[key] = true
				after = append(after, Package{
					Name:    pkgName,
					Version: v,
				})
			}
		}
	}

	return before, after
}

// ExtractUpdatedPackages parses normalized nix store diff-closures text and
// returns the list of packages that were updated or added to a new version.
//
// Packages with only size changes, deletions (-> ∅), or missing versions (ε) are ignored.
func ExtractUpdatedPackages(diffText string) []Package {
	_, after := ExtractPackageChanges(diffText)
	return after
}

// nonVersionSuffixes lists source archive, metadata, and Nix builder helper suffixes
// that appear alongside real package versions in derivation closure diffs (for example,
// "2.16.0.0.tar.gz.drv", "2.15.0.1-r1.cabal.drv", or "5.0.0-vendor.drv").
//
// Why drop Nix builder suffixes (such as -vendor and -vendor-staging) instead of keeping them:
// OSV compares versions using ecosystem rules. SemVer treats "5.0.0-vendor" as a pre-release
// older than "5.0.0", and PyPI (PEP 440) treats invalid suffixes as legacy versions older than
// all normal releases, falsely reporting already-fixed vulnerabilities on updated packages.
var nonVersionSuffixes = []string{
	".tar.gz",
	".tar.xz",
	".tar.bz2",
	".tar.zst",
	".tar.lz",
	".tgz",
	".zip",
	".cabal",
	".diff",
	"-vendor-staging",
	"-vendor",
	"-go-modules",
	"-npm-deps",
	"-pnpm-deps",
	"-yarn-deps",
	"-source",
	"-env-bin",
	"-env",
}

func isNonVersionToken(token string) bool {
	for _, suffix := range nonVersionSuffixes {
		if strings.HasSuffix(token, suffix) {
			return true
		}
	}
	return false
}

func parseVersions(part string) []string {
	tokens := strings.Split(part, ",")
	var rawVersions []string
	for _, token := range tokens {
		t := strings.TrimSpace(token)
		if t == "" || t == "∅" || t == "ε" {
			continue
		}
		// Size diffs start with '+' or '-' and end with 'B' (e.g. "+13.9 KiB", "-6597.8 KiB")
		if (strings.HasPrefix(t, "+") || strings.HasPrefix(t, "-")) && strings.HasSuffix(t, "B") {
			continue
		}
		// Patch files (e.g. "141-rust.patch", "fix.patch.drv") appear as derivation tokens in closure diffs.
		// These are build patches rather than package versions; querying OSV with them causes false queries.
		if strings.Contains(t, ".patch") {
			continue
		}
		// Strip .drv suffix from derivation closure diffs so OSV version matching works against upstream versions.
		t = strings.TrimSuffix(t, ".drv")
		if t == "" || isNonVersionToken(t) {
			continue
		}
		rawVersions = append(rawVersions, t)
	}
	return rawVersions
}
