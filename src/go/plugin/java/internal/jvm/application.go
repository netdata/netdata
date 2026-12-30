// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Application identifies one Java application of this host with all its replicas
// and versions. One job monitors one application. JVMs belong to the same
// application only when all fields are equal.
type Application struct {
	// Name is the JAR file name without ".jar" and version, and never ends in ".jar".
	// It is empty when the JAR is not known.
	Name string
	// Service is the systemd service without ".service" and instance. Outside a
	// service it is empty, and Account names the owner of the process instead.
	Service string
	Account string
}

// JobName returns the only name that the job of this application can have.
func (a Application) JobName() string {
	if a.Service != "" {
		return boundJobName(jobNamePart(a.Name) + "@" + jobNamePart(a.Service))
	}
	return boundJobName(jobNamePart(a.Name) + "@~" + jobNamePart(a.Account))
}

// maxJobName bounds a job name as the Agent encodes it. The Agent saves a job in a
// file with this name, "java:collector:java:" in front and ".dyncfg" at the end.
// A file name has up to 255 bytes, and the encoding makes 33 of these two.
const maxJobName = 200

// boundJobName replaces the end of a longer name with a hash of the whole name.
func boundJobName(name string) string {
	const hashSize = 8
	end := maxJobName - len("_") - 2*hashSize
	size, cut := 0, 0
	for i, r := range name {
		if size <= end {
			cut = i
		}
		size += encodedSize(r)
	}
	if size <= maxJobName {
		return name
	}
	hash := sha256.Sum256([]byte(name))
	return name[:cut] + "_" + hex.EncodeToString(hash[:hashSize])
}

// encodedSize is what one character takes in the file name. The Agent encodes each
// byte outside ASCII with three characters, and nothing else that a job name has.
func encodedSize(r rune) int {
	if r < utf8.RuneSelf {
		return 1
	}
	return 3 * utf8.RuneLen(r)
}

// jobNamePart replaces what job names cannot contain, the separators of the
// parts, and what the Agent replaces in the names and labels of charts.
// Applications that differ only in these characters share one job name, so only
// one of them can have a job.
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

// applicationName returns the name of the application in a JAR.
func applicationName(jar string) string {
	name := jar
	for strings.HasSuffix(name, jarSuffix) {
		name = withoutVersion(strings.TrimSuffix(name, jarSuffix))
	}
	return name
}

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
