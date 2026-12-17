// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const discoverEvery = 5 * time.Minute

type jailStatus struct {
	name   string
	failed int64
	banned int64
}

func (c *Collector) collect(ctx context.Context) ([]jailStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now := c.now(); now.After(c.nextDiscovery) {
		bs, err := c.exec.status()
		if err != nil {
			return nil, fmt.Errorf("listing jails: %w", err)
		}
		jails, err := parseFail2banStatus(bs)
		if err != nil {
			return nil, err
		}
		c.Debugf("discovered %d jails: %v", len(jails), jails)
		c.jails = jails
		c.nextDiscovery = now.Add(discoverEvery)
	}

	statuses := make([]jailStatus, 0, len(c.jails))
	for _, jail := range c.jails {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.Debugf("querying status for jail '%s'", jail)
		bs, err := c.exec.jailStatus(jail)
		if errors.Is(err, errJailNotExist) {
			c.nextDiscovery = time.Time{}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("querying jail %q: %w", jail, err)
		}
		failed, banned, err := parseFail2banJailStatus(bs)
		if err != nil {
			return nil, fmt.Errorf("parsing status for jail %q: %w", jail, err)
		}
		statuses = append(statuses, jailStatus{
			name:   jail,
			failed: failed,
			banned: banned,
		})
	}
	return statuses, ctx.Err()
}

func parseFail2banJailStatus(jailStatus []byte) (failed, banned int64, err error) {
	const (
		failedSub = "Currently failed:"
		bannedSub = "Currently banned:"
	)

	var failedFound, bannedFound bool

	sc := bufio.NewScanner(bytes.NewReader(jailStatus))

	for sc.Scan() && !(failedFound && bannedFound) {
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}

		if !failedFound {
			if _, after, ok := strings.Cut(text, failedSub); ok {
				failedFound = true
				s := strings.TrimSpace(after)
				if failed, err = strconv.ParseInt(s, 10, 64); err != nil {
					return 0, 0, fmt.Errorf("failed to parse currently failed value (%s): %v", s, err)
				}
			}
		}
		if !bannedFound {
			if _, after, ok := strings.Cut(text, bannedSub); ok {
				bannedFound = true
				s := strings.TrimSpace(after)
				if banned, err = strconv.ParseInt(s, 10, 64); err != nil {
					return 0, 0, fmt.Errorf("failed to parse currently banned value (%s): %v", s, err)
				}
			}
		}
	}

	if !failedFound || !bannedFound {
		return 0, 0, errors.New("failed to find failed and banned values")
	}

	return failed, banned, nil
}

func parseFail2banStatus(status []byte) ([]string, error) {
	const sub = "Jail list:"

	var jails []string

	sc := bufio.NewScanner(bytes.NewReader(status))

	for sc.Scan() {
		text := strings.TrimSpace(sc.Text())

		if _, after, ok := strings.Cut(text, sub); ok {
			s := strings.ReplaceAll(after, ",", "")
			jails = strings.Fields(s)
			break
		}
	}

	if len(jails) == 0 {
		return nil, errors.New("failed to find jails")
	}

	return jails, nil
}
