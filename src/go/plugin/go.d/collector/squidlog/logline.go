// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// The known fields and their codes in the logformat of Squid: https://www.squid-cache.org/Doc/config/logformat/
const (
	fieldRespTime   = "resp_time"      // %tr
	fieldClientAddr = "client_address" // %>a, %>A
	fieldCacheCode  = "cache_code"     // %Ss
	fieldHTTPCode   = "http_code"      // %>Hs
	fieldRespSize   = "resp_size"      // %<st
	fieldReqMethod  = "req_method"     // %rm
	fieldHierCode   = "hier_code"      // %Sh
	fieldServerAddr = "server_address" // %<a, %<A
	fieldMimeType   = "mime_type"      // %mt

	// The native format has pairs of fields.
	fieldResultCode = "result_code" // %Ss/%>Hs
	fieldHierarchy  = "hierarchy"   // %Sh/%<a
)

func isKnownField(name string) bool {
	switch name {
	case fieldRespTime, fieldClientAddr, fieldCacheCode, fieldHTTPCode, fieldRespSize, fieldReqMethod, fieldHierCode,
		fieldServerAddr, fieldMimeType, fieldResultCode, fieldHierarchy:
		return true
	}
	return false
}

// The errors must not have the value: it can be any text from the log file.
var (
	errEmptyLine     = errors.New("no known fields")
	errBadRespTime   = errors.New("bad resp_time")
	errBadClientAddr = errors.New("bad client_address")
	errBadCacheCode  = errors.New("bad cache_code")
	errBadHTTPCode   = errors.New("bad http_code")
	errBadRespSize   = errors.New("bad resp_size")
	errBadReqMethod  = errors.New("bad req_method")
	errBadHierCode   = errors.New("bad hier_code")
	errBadServerAddr = errors.New("bad server_address")
	errBadResultCode = errors.New("bad result_code")
	errBadHierarchy  = errors.New("bad hierarchy")
)

// logLine has the values of one line. A missing value is an empty string or noNumber.
type logLine struct {
	respTime   int64 // milliseconds
	clientAddr string
	cacheCode  string
	httpCode   int    // only a known code
	respSize   int64  // bytes
	reqMethod  string // only a known method
	hierCode   string
	serverAddr string
	mimeType   string // only a known type, without the subtype
}

const noNumber = -1

var emptyLogLine = logLine{
	respTime: noNumber,
	httpCode: noNumber,
	respSize: noNumber,
}

func newEmptyLogLine() *logLine {
	line := emptyLogLine
	return &line
}

func (l *logLine) reset() { *l = emptyLogLine }

func (l *logLine) empty() bool { return *l == emptyLogLine }

func (l *logLine) hasRespTime() bool      { return l.respTime != noNumber }
func (l *logLine) hasClientAddress() bool { return l.clientAddr != "" }
func (l *logLine) hasCacheCode() bool     { return l.cacheCode != "" }
func (l *logLine) hasHTTPCode() bool      { return l.httpCode != noNumber }
func (l *logLine) hasRespSize() bool      { return l.respSize != noNumber }
func (l *logLine) hasReqMethod() bool     { return l.reqMethod != "" }
func (l *logLine) hasHierCode() bool      { return l.hierCode != "" }
func (l *logLine) hasServerAddress() bool { return l.serverAddr != "" }
func (l *logLine) hasMimeType() bool      { return l.mimeType != "" }

// Assign sets a field. It returns an error when the value shows that the format does not fit the line. Values that
// clients and servers choose, such as a method or a MIME type, can be unusual in a line that does fit.
func (l *logLine) Assign(field string, value string) error {
	// Squid logs `-` for a missing value.
	if value == "" || value == "-" {
		return nil
	}

	switch field {
	case fieldRespTime:
		return assignNumber(&l.respTime, value, errBadRespTime)
	case fieldClientAddr:
		l.clientAddr = value
	case fieldCacheCode:
		return l.assignCacheCode(value)
	case fieldHTTPCode:
		return l.assignHTTPCode(value)
	case fieldRespSize:
		return assignNumber(&l.respSize, value, errBadRespSize)
	case fieldReqMethod:
		return l.assignReqMethod(value)
	case fieldHierCode:
		return l.assignHierCode(value)
	case fieldServerAddr:
		l.serverAddr = value
	case fieldMimeType:
		l.assignMimeType(value)
	case fieldResultCode:
		return l.assignPair(fieldCacheCode, fieldHTTPCode, value, errBadResultCode)
	case fieldHierarchy:
		return l.assignPair(fieldHierCode, fieldServerAddr, value, errBadHierarchy)
	}
	return nil
}

func (l *logLine) assignPair(field1, field2, value string, errBad error) error {
	value1, value2, ok := strings.Cut(value, "/")
	if !ok || value1 == "" {
		return errBad
	}
	if err := l.Assign(field1, value1); err != nil {
		return err
	}
	return l.Assign(field2, value2)
}

func assignNumber(number *int64, value string, errBad error) error {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return errBad
	}
	*number = n
	return nil
}

// assignHTTPCode also keeps the codes that the Squid documentation adds to those of HTTP: 0 for no response, and 600 to
// 603. Squid 4 logs any other number with three digits that a server sends, such as 042 or 999.
func (l *logLine) assignHTTPCode(value string) error {
	code, err := strconv.ParseUint(value, 10, 16)
	if err != nil || len(value) != 3 && code != 0 {
		return errBadHTTPCode
	}
	if code == 0 || code >= 100 && code <= 603 {
		l.httpCode = int(code)
	}
	return nil
}

// assignCacheCode accepts tags that start with the transport, such as `TCP_MEM_HIT`. Requests that fail early have
// `NONE`, `NONE_NONE` since Squid 5, or `TAG_NONE` before Squid 4.
func (l *logLine) assignCacheCode(value string) error {
	transport, tags, _ := strings.Cut(value, "_")
	switch transport {
	case "NONE":
	case "TCP", "UDP", "TAG":
		if tags == "" {
			return errBadCacheCode
		}
	default:
		return errBadCacheCode
	}
	for i := range len(tags) {
		if c := tags[i]; c != '_' && (c < 'A' || c > 'Z') {
			return errBadCacheCode
		}
	}
	l.cacheCode = value
	return nil
}

// assignHierCode does not accept unknown codes, because a user name with a space moves its second word to this field.
// `TIMEOUT_` comes before any code when other caches do not answer in time.
func (l *logLine) assignHierCode(value string) error {
	code := strings.TrimPrefix(value, "TIMEOUT_")
	if !isKnownHierCode(strings.TrimPrefix(code, "HIER_")) {
		return errBadHierCode
	}
	l.hierCode = value
	return nil
}

// The codes of Squid 3.5 to 7 (src/hier_code.h), and three of Squid 2. In the log, only NONE and DIRECT have the prefix
// `HIER_`.
func isKnownHierCode(code string) bool {
	switch code {
	case "NONE", "DIRECT", "SIBLING_HIT", "PARENT_HIT", "DEFAULT_PARENT", "SINGLE_PARENT", "FIRSTUP_PARENT",
		"FIRST_PARENT_MISS", "CLOSEST_PARENT_MISS", "CLOSEST_PARENT", "CLOSEST_DIRECT", "NO_DIRECT_FAIL",
		"SOURCE_FASTEST", "ROUNDROBIN_PARENT", "CD_PARENT_HIT", "CD_SIBLING_HIT", "CARP", "ANY_OLD_PARENT",
		"USERHASH_PARENT", "SOURCEHASH_PARENT", "PINNED", "ORIGINAL_DST", "STANDBY_POOL",
		"NO_PARENT_DIRECT", "CACHE_DIGEST_HIT", "NO_CACHE_DIGEST_DIRECT":
		return true
	}
	return false
}

// reReqMethod matches the methods that HTTP allows, except for plain numbers. A client can send any of them. Only the
// known ones are kept, so that clients cannot add dimensions.
var reReqMethod = regexp.MustCompile("^[0-9!#$%&'*+.^_`|~-]*[A-Za-z][0-9A-Za-z!#$%&'*+.^_`|~-]*$")

func (l *logLine) assignReqMethod(value string) error {
	if isKnownReqMethod(value) {
		l.reqMethod = value
		return nil
	}
	if !reReqMethod.MatchString(value) {
		return errBadReqMethod
	}
	return nil
}

// The methods that Squid knows (src/http/MethodType.h), its name for no method, and the requests of other caches.
func isKnownReqMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE", "PURGE", "PRI",
		"LINK", "UNLINK", "BIND", "UNBIND", "REBIND",
		"PROPFIND", "PROPPATCH", "MKCOL", "COPY", "MOVE", "LOCK", "UNLOCK", "SEARCH", "ACL", "MKCALENDAR", "ORDERPATCH",
		"VERSION-CONTROL", "CHECKOUT", "CHECKIN", "UNCHECKOUT", "REPORT", "UPDATE", "LABEL", "MERGE", "BASELINE-CONTROL",
		"MKWORKSPACE", "MKACTIVITY", "MKREDIRECTREF", "UPDATEREDIRECTREF",
		"NONE",
		"ICP_QUERY", "HTCP_NOP", "HTCP_TST", "HTCP_MON", "HTCP_SET", "HTCP_CLR":
		return true
	}
	return false
}

func (l *logLine) assignMimeType(value string) {
	mimeType, _, _ := strings.Cut(value, "/")
	switch mimeType {
	case "application", "audio", "font", "image", "message", "model", "multipart", "text", "video":
		l.mimeType = mimeType
	}
}

// reAddress matches IP addresses, host names, and the names of parent proxies.
var reAddress = regexp.MustCompile(`^[0-9A-Za-z.:_-]+$`)

// verify makes the checks that are too slow for every line. The line that a job starts with must pass them.
func (l *logLine) verify() error {
	if l.empty() {
		return errEmptyLine
	}
	if l.hasClientAddress() && !reAddress.MatchString(l.clientAddr) {
		return errBadClientAddr
	}
	if l.hasServerAddress() && !reAddress.MatchString(l.serverAddr) {
		return errBadServerAddr
	}
	return nil
}
