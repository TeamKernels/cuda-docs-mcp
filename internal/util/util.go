// Package util holds tiny helpers shared by several packages.
package util

import (
	"regexp"
	"strings"
)

// Tokens is the single token estimate used everywhere: ceil(bytes/4).
func Tokens(s string) int { return (len(s) + 3) / 4 }

var verRe = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?)`)

// FirstVersion returns the first X.Y[.Z] found in s.
func FirstVersion(s string) string { return verRe.FindString(s) }

var sanitizeRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Sanitize makes s usable as a source name.
func Sanitize(s string) string {
	s = strings.Trim(sanitizeRe.ReplaceAllString(s, "-"), "-.")
	if len(s) > 32 {
		s = s[:32]
	}
	if s == "" {
		s = "src"
	}
	return s
}
