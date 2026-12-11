package main

import (
	"bufio"
	"io"
	"strings"
)

// waitForStdinStop returns on EOF, a read error, or a QUIT command.
func waitForStdinStop(in io.Reader) {
	rd := bufio.NewReader(in)
	inPayload := false
	for {
		line, err := readBoundedLine(rd)
		if err != nil {
			return
		}
		if inPayload {
			// A QUIT line inside a payload is payload data.
			inPayload = line != "FUNCTION_PAYLOAD_END"
			continue
		}
		if line == "QUIT" {
			return
		}
		inPayload = strings.HasPrefix(line, "FUNCTION_PAYLOAD ")
	}
}

// readBoundedLine reads one complete line from rd. Lines exceeding 1 MiB are
// consumed and returned as ("", nil), so the caller can keep reading.
// ("", err) signals EOF or a real I/O error and the caller should exit.
func readBoundedLine(rd *bufio.Reader) (string, error) {
	const limit = 1 << 20
	var sb strings.Builder
	accumulated := 0
	oversized := false
	for {
		part, isPrefix, err := rd.ReadLine()
		if err != nil {
			return "", err
		}
		accumulated += len(part)
		if accumulated > limit {
			oversized = true
		}
		if !oversized {
			sb.Write(part)
		}
		if !isPrefix {
			if oversized {
				return "", nil
			}
			return sb.String(), nil
		}
	}
}
