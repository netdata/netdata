// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

// readDHCPConfig returns the dynamic DHCP ranges, IPv4 first, and the static host addresses of the Dnsmasq
// configuration: conf_path, conf_dir and the files and directories they include. Files that cannot be read are
// skipped.
func (c *Collector) readDHCPConfig() ([]iprange.Range, []netip.Addr) {
	files := findConfigFiles(c.ConfPath, c.ConfDir)
	for _, file := range files {
		c.Debugf("reading DHCP configuration from '%s'", file.path)
	}

	return c.dhcpRanges(files), c.dhcpHosts(files)
}

func (c *Collector) dhcpRanges(files []*configFile) []iprange.Range {
	var ranges []iprange.Range
	seen := make(map[string]bool)

	for _, file := range files {
		for _, value := range file.values("dhcp-range") {
			r := parseDHCPRange(value)
			if r == nil || seen[r.String()] {
				continue
			}
			seen[r.String()] = true

			c.Debugf("adding dhcp-range '%s'", r)
			ranges = append(ranges, r)
		}
	}

	// An address counts in the first range that contains it, so keep the configuration order within a family.
	slices.SortStableFunc(ranges, func(a, b iprange.Range) int { return cmp.Compare(a.Family(), b.Family()) })

	return ranges
}

func (c *Collector) dhcpHosts(files []*configFile) []netip.Addr {
	var hosts []netip.Addr
	seen := make(map[string]bool)

	for _, file := range files {
		for _, value := range file.values("dhcp-host") {
			s := parseDHCPHostAddress(value)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true

			addr, err := netip.ParseAddr(s)
			if err != nil {
				c.Warning("error on parsing dhcp-host: invalid address, skipping it")
				continue
			}

			c.Debugf("adding dhcp-host '%s'", s)
			hosts = append(hosts, addr)
		}
	}

	return hosts
}

// parseDHCPRange returns the range of a dhcp-range value: the first address and the address after it. It returns nil
// for a value without a dynamic range, such as a static or a router advertisement mode.
//
//	192.168.0.50,192.168.0.150,12h
//	192.168.0.50,192.168.0.150,255.255.255.0,12h
//	set:red,1.1.1.50,1.1.2.150, 255.255.252.0
//	192.168.0.0,static
//	1234::2,1234::500, 64, 12h
//	1234::2,1234::500
//	1234::2,1234::500, slaac
//	1234::,ra-only
//	1234::,ra-names
//	1234::,ra-stateless
func parseDHCPRange(value string) iprange.Range {
	if strings.Contains(value, "ra-stateless") {
		return nil
	}

	var start netip.Addr
	for part := range strings.SplitSeq(strings.ReplaceAll(value, " ", ""), ",") {
		addr, _ := netip.ParseAddr(part)
		if !start.IsValid() {
			start = addr
			continue
		}
		return iprange.New(start, addr)
	}

	return nil
}

var (
	reDHCPHostV4 = regexp.MustCompile(`(?:[0-9]{1,3}\.){3}[0-9]{1,3}`)
	reDHCPHostV6 = regexp.MustCompile(`\[([0-9a-f.:]+)]`)
)

// parseDHCPHostAddress returns the address of a dhcp-host value, or an empty string when it has none. IPv6 addresses
// are in square brackets.
//
//	11:22:33:44:55:66,192.168.0.60
//	11:22:33:44:55:66,fred,192.168.0.60,45m
//	11:22:33:44:55:66,12:34:56:78:90:12,192.168.0.60
//	bert,192.168.0.70,infinite
//	id:01:02:02:04,192.168.0.60
//	id:ff:00:00:00:00:00:02:00:00:02:c9:00:f4:52:14:03:00:28:05:81,192.168.0.61
//	id:marjorie,192.168.0.60
//	id:00:01:00:01:16:d2:83:fc:92:d4:19:e2:d8:b2, fred, [1234::5]
func parseDHCPHostAddress(value string) string {
	value = strings.ReplaceAll(value, " ", "")

	if strings.Contains(value, "[") {
		return strings.Trim(reDHCPHostV6.FindString(value), "[]")
	}
	return reDHCPHostV4.FindString(value)
}

type (
	configOption struct {
		key, value string
	}

	configFile struct {
		path    string
		options []configOption
	}
)

func (cf *configFile) values(key string) []string {
	var values []string
	for _, o := range cf.options {
		if o.key == key {
			values = append(values, o.value)
		}
	}
	return values
}

func readConfigFile(path string) (*configFile, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	cf := configFile{
		path: path,
	}
	// Dnsmasq reads lines of any length, so a line is not limited to a scanner buffer here either.
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if option, ok := parseConfigLine(line); ok {
			cf.options = append(cf.options, option)
		}
		if errors.Is(err, io.EOF) {
			return &cf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func parseConfigLine(line string) (configOption, bool) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
		return configOption{}, false
	}

	parts := strings.Split(strings.ReplaceAll(line, " ", ""), "=")
	if len(parts) != 2 {
		return configOption{}, false
	}
	return configOption{
		key:   parts[0],
		value: parts[1],
	}, true
}

func openRegularFile(path string) (f *os.File, err error) {
	defer func() {
		if err != nil && f != nil {
			_ = f.Close()
		}
	}()

	f, err = os.Open(path)
	if err != nil {
		return nil, err
	}

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("'%s' is not a regular file", path)
	}
	return f, nil
}

func findConfigFiles(confPath, confDir string) []*configFile {
	finder := configFinder{
		entryConfig: confPath,
		entryDir:    confDir,
	}
	return finder.find()
}

// configFinder follows the conf-file and conf-dir options as Dnsmasq does, reading each file and directory once.
type configFinder struct {
	entryConfig    string
	entryDir       string
	visitedConfigs map[string]bool
	visitedDirs    map[string]bool
}

func (f *configFinder) find() []*configFile {
	f.visitedConfigs = make(map[string]bool)
	f.visitedDirs = make(map[string]bool)

	configs := f.recursiveFind(f.entryConfig)

	for _, file := range f.entryDirFiles() {
		configs = append(configs, f.recursiveFind(file)...)
	}
	return configs
}

func (f *configFinder) entryDirFiles() []string {
	if f.entryDir == "" {
		return nil
	}
	files, err := parseConfDir(f.entryDir).files()
	if err != nil {
		return nil
	}
	return files
}

func (f *configFinder) recursiveFind(path string) []*configFile {
	if f.visitedConfigs[path] {
		return nil
	}

	config, err := readConfigFile(path)
	if err != nil {
		return nil
	}

	f.visitedConfigs[path] = true
	configs := []*configFile{config}

	for _, file := range config.values("conf-file") {
		configs = append(configs, f.recursiveFind(file)...)
	}

	for _, value := range config.values("conf-dir") {
		if value == "" {
			continue
		}

		dir := parseConfDir(value)
		if f.visitedDirs[dir.path] {
			continue
		}
		f.visitedDirs[dir.path] = true

		files, err := dir.files()
		if err != nil {
			continue
		}

		for _, file := range files {
			configs = append(configs, f.recursiveFind(file)...)
		}
	}
	return configs
}

type (
	extension string

	extensions []extension

	configDir struct {
		path    string
		include extensions
		exclude extensions
	}
)

func (e extension) match(filename string) bool {
	return strings.HasSuffix(filename, string(e))
}

func (es extensions) match(filename string) bool {
	return slices.ContainsFunc(es, func(e extension) bool { return e.match(filename) })
}

// parseConfDir parses a conf-dir value: a directory, then extensions to skip, or to read exclusively when they start
// with '*'.
//
//	/etc/dnsmasq.d,.bak
//	/etc/dnsmasq.d/,*.conf
func parseConfDir(value string) configDir {
	parts := strings.Split(value, ",")
	dir := configDir{
		path: parts[0],
	}

	for _, arg := range parts[1:] {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		if strings.HasPrefix(arg, "*") {
			dir.include = append(dir.include, extension(arg[1:]))
		} else {
			dir.exclude = append(dir.exclude, extension(arg))
		}
	}
	return dir
}

// isValidFilename rejects the names Dnsmasq always skips in a conf-dir: names that start with '.', end with '~', or
// start and end with '#'.
func (cd configDir) isValidFilename(filename string) bool {
	switch {
	default:
		return true
	case strings.HasPrefix(filename, "."):
	case strings.HasSuffix(filename, "~"):
	case strings.HasPrefix(filename, "#") && strings.HasSuffix(filename, "#"):
	}
	return false
}

func (cd configDir) match(filename string) bool {
	switch {
	default:
		return true
	case !cd.isValidFilename(filename):
	case len(cd.include) > 0 && !cd.include.match(filename):
	case cd.exclude.match(filename):
	}
	return false
}

// files returns the regular files of the directory that match, sorted by name.
func (cd configDir) files() ([]string, error) {
	entries, err := os.ReadDir(cd.path)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, entry := range entries {
		if !cd.match(entry.Name()) {
			continue
		}
		path := filepath.Join(cd.path, entry.Name())
		// Stat follows symbolic links: Dnsmasq reads a link to a regular file.
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, path)
	}
	return files, nil
}
