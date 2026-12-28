// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"regexp"
	"strings"
	"unicode"
)

// Application identifies one Java application of this host with all its replicas
// and versions. One job monitors one application. JVMs belong to the same
// application only when all fields are equal.
type Application struct {
	// Name is the JAR file name without ".jar" and version. It is empty when the
	// JAR is not known.
	Name string
	// Service is the systemd service without ".service" and instance. Outside a
	// service it is empty, and Account names the owner of the process instead.
	Service string
	Account string
}

// JobName returns the only name that the job of this application can have, or an
// empty string when the JAR is not known.
func (a Application) JobName() string {
	switch {
	case a.Name == "":
		return ""
	case a.Service != "":
		return jobNamePart(a.Name) + "@" + jobNamePart(a.Service)
	default:
		return jobNamePart(a.Name) + "@~" + jobNamePart(a.Account)
	}
}

// jobNamePart replaces what job names cannot contain, the separators of the
// parts, and what the Agent replaces in chart IDs. Applications whose charts
// would get the same IDs therefore share one job name, and only one of them can
// have a job.
func jobNamePart(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, s)
}

var (
	// A single number has up to three digits or is a date. Others can be ports.
	shortVersion  = regexp.MustCompile(`^(\d{1,3}|20\d{6})$`)
	dottedVersion = regexp.MustCompile(`(?i)^v?\d+(\.\d+)+(\.(` + qualifierWords + `))?$`)

	buildNumber = regexp.MustCompile(`^\d+(\.\d+)*$`)
	// "git describe" puts a g in front of the commit.
	commit    = regexp.MustCompile(`^g?[0-9a-f]{7,40}$`)
	qualifier = regexp.MustCompile(`(?i)^(` + qualifierWords + `)$`)
)

// The last three name archives that contain an application with its libraries.
const qualifierWords = `(alpha|beta|build|cr|m|rc|sr)\.?\d+|alpha|beta|build|final|ga|rc|release|snapshot|all|boot|exec`

// withoutVersion removes the version from the end of a JAR name. In doubt the name
// stays as it is. A remaining version costs a new job per release, but a part
// removed by mistake would let one opt-in cover another application.
func withoutVersion(name string) string {
	parts := strings.Split(name, "-")
	for i := 1; i < len(parts); i++ {
		if isVersion(parts[i-1], parts[i:]) {
			return strings.Join(parts[:i], "-")
		}
	}
	return name
}

// isVersion reports whether a version starts here and nothing else follows it.
func isVersion(previous string, parts []string) bool {
	dotted := dottedVersion.MatchString(parts[0])
	if previous == "" || !dotted && (!shortVersion.MatchString(parts[0]) || buildNumber.MatchString(previous)) {
		return false
	}
	for _, part := range parts[1:] {
		switch {
		case qualifier.MatchString(part):
		case commit.MatchString(part) && strings.ContainsAny(part, "0123456789"):
		case dotted && buildNumber.MatchString(part):
		default:
			return false
		}
	}
	return true
}
