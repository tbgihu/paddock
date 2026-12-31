package main

import (
	_ "embed"
	"strconv"
	"strings"
)

// version is this Paddock's number, which VERSION alone holds: it is part of the signed source,
// and the commit that is release X.Y.Z says X.Y.Z there.
//
//go:embed VERSION
var versionFile string
var version = strings.TrimSpace(versionFile)

// sourceCommit is the full commit this build was made from, set with -ldflags by
// the installer. A build without one can't tell what is new, so it can't
// update itself.
var sourceCommit = ""

// versionText is the version as a person reads it, with the commit it was built from.
func versionText() string {
	if sourceCommit == "" {
		return version + " (local)"
	}
	return version + " (" + sourceCommit[:min(len(sourceCommit), 7)] + ")"
}

// parseVersion reads "X.Y.Z" (Semantic Versioning, without pre-releases): three plain numbers.
func parseVersion(s string) (v [3]int, ok bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil || strconv.FormatUint(n, 10) != p {
			return v, false
		}
		v[i] = int(n)
	}
	return v, true
}

// newer: version a comes after b. One that can't be read comes after none, and none after it.
func newer(a, b string) bool {
	x, ok := parseVersion(a)
	y, known := parseVersion(b)
	if !ok || !known {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}
