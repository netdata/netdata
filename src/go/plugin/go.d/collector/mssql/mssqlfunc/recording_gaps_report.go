// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// blockedProcessReport is one event.
type blockedProcessReport struct {
	at       time.Time
	digest   [sha256.Size]byte
	blocked  reportedProcess
	blocking reportedProcess

	waiter  int
	blocker int // unknownBlocker when SQL Server cannot name it
}

type reportedProcess struct {
	Session        string `xml:"spid,attr"` // empty when SQL Server cannot name it
	Request        string `xml:"sbid,attr"`
	Task           string `xml:"ecid,attr"`
	Status         string `xml:"status,attr"`
	WaitTimeMs     int64  `xml:"waittime,attr"`
	WaitResource   string `xml:"waitresource,attr"`
	LockMode       string `xml:"lockMode,attr"` // only while it waits for a lock
	Application    string `xml:"clientapp,attr"`
	Host           string `xml:"hostname,attr"`
	Login          string `xml:"loginname,attr"`
	IsolationLevel string `xml:"isolationlevel,attr"` // such as "read committed (2)"
	Transactions   int    `xml:"trancount,attr"`
	Transaction    int64  `xml:"xactid,attr"`
	DatabaseID     int    `xml:"currentdb,attr"`
	Database       string `xml:"currentdbname,attr"`
	Query          string `xml:"inputbuf"`
}

// reportParser keeps one copy of texts that repeat, such as the query of a blocker in the reports of its waiters.
type reportParser struct {
	texts map[string]string
}

// controlCharacters are references that SQL Server writes and XML 1.0 does not allow.
var controlCharacters = regexp.MustCompile(`&#(x0*([0-8bcBC]|[eE]|[fF]|1[0-9a-fA-F])|0*([0-8]|1[124-9]|2[0-9]|3[01]));`)

func (p reportParser) parse(event string) (blockedProcessReport, error) {
	const open, end = "<blocked-process-report", "</blocked-process-report>"
	from := strings.Index(event, open)
	to := strings.LastIndex(event, end)
	if from < 0 || to < from {
		return blockedProcessReport{}, errors.New("no blocked process report")
	}
	text := event[from : to+len(end)]
	for _, stack := range []string{"stackFrames", "executionStack"} { // most of the text
		text = withoutElement(text, stack)
	}
	if strings.Contains(text, "&#") {
		text = controlCharacters.ReplaceAllString(text, " ")
	}
	var parsed struct {
		Blocked  reportedProcess `xml:"blocked-process>process"`
		Blocking reportedProcess `xml:"blocking-process>process"`
	}
	if err := xml.Unmarshal([]byte(text), &parsed); err != nil {
		return blockedProcessReport{}, err
	}
	waiter, err := strconv.Atoi(parsed.Blocked.Session)
	if err != nil || waiter <= 0 {
		return blockedProcessReport{}, errors.New("no blocked session")
	}
	blocker, err := strconv.Atoi(parsed.Blocking.Session)
	if err != nil || blocker == 0 {
		blocker = unknownBlocker
	}
	for _, process := range []*reportedProcess{&parsed.Blocked, &parsed.Blocking} {
		process.Query = strings.TrimSpace(process.Query)
		for _, s := range []*string{
			&process.Session, &process.Request, &process.Task, &process.Status, &process.WaitResource, &process.LockMode,
			&process.Application, &process.Host, &process.Login, &process.IsolationLevel, &process.Database, &process.Query,
		} {
			*s = p.shared(*s)
		}
	}
	return blockedProcessReport{
		blocked:  parsed.Blocked,
		blocking: parsed.Blocking,
		waiter:   waiter,
		blocker:  blocker,
	}, nil
}

func (p reportParser) shared(text string) string {
	if known, ok := p.texts[text]; ok {
		return known
	}
	p.texts[text] = text
	return text
}

func withoutElement(text, name string) string {
	open, end := "<"+name+">", "</"+name+">"
	if !strings.Contains(text, open) {
		return text
	}
	var out strings.Builder
	for {
		from := strings.Index(text, open)
		if from < 0 {
			break
		}
		length := strings.Index(text[from:], end)
		if length < 0 {
			break
		}
		out.WriteString(text[:from])
		text = text[from+length+len(end):]
	}
	out.WriteString(text)
	return out.String()
}
