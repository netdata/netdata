// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// outcomes are the last applied and the last unknown outcome of a Function and group, kept apart so a request that
// ends unknown never hides one that applied, as when an earlier choice's request times out after a later one applied.
type outcomes struct {
	applied, unknown outcome
}

type outcomeKey struct{ method, group string }

// outcome is what a chosen request did, by its choice ID: applied, as the group answered, or unknown, when the request
// ended before the group answered (canceled or timed out), so the group may have applied it. A request the group
// answered without a change records nothing: its choice stays current while this member does not change.
type outcome struct {
	id      string
	applied bool
	// result is the group's answer to an applied request.
	result string
	// at is when the request was answered or ended.
	at time.Time
}

// choices are the group list's entries for the running groups, by name.
func (h *handler) choices(m method, groups []status.Group) []funcapi.ParamOption {
	window := h.now().UnixNano() / int64(choiceWindow)
	options := make([]funcapi.ParamOption, 0, len(groups))
	for _, g := range groups {
		options = append(options, funcapi.ParamOption{
			ID:   h.choice(m, g, window),
			Name: g.Name,
		})
	}
	slices.SortFunc(options, func(a, b funcapi.ParamOption) int { return strings.Compare(a.Name, b.Name) })
	return options
}

// choice is the ID of a group's entry in the group list: the group name and a token of the request, the group, the
// state of this Agent's member in it and the time window. Every request changes only this member, and anything that
// makes a listed request out of date changes this member too: an applied request, a step-down after another member's
// takeover, a hold or a resume through another request. The state includes when the member took its role, so the
// token changes even when the role returns to what it was; peers joining or leaving do not change it. The token is a
// MAC under the process's key: it shows nothing, and only the token, not the group name before it, makes an ID valid.
func (h *handler) choice(m method, g status.Group, window int64) string {
	mac := hmac.New(sha256.New, []byte(h.key))
	_, _ = fmt.Fprintf(mac, "%q %q %d\n", m.id, g.Name, window)
	for _, member := range g.Members {
		if member.Local {
			_, _ = fmt.Fprintf(mac, "%q %q %q %d %d\n", member.ID, member.Membership, member.Role, member.Epoch,
				member.Since.UnixNano())
		}
	}
	return g.Name + ":" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// validChoice reports whether id is the group's current choice, listed in this time window or the previous one.
// The group can still change between this check and the request reaching it; the next re-sent request then changes
// nothing.
func (h *handler) validChoice(m method, g status.Group, id string) bool {
	window := h.now().UnixNano() / int64(choiceWindow)
	return hmac.Equal([]byte(id), []byte(h.choice(m, g, window))) ||
		hmac.Equal([]byte(id), []byte(h.choice(m, g, window-1)))
}

// record keeps o as the group's last applied or last unknown outcome for the Function. It never replaces the outcome
// of the same choice: of two overlapping requests of one choice, only the first applies, and the second, which changed
// nothing, leaves no outcome. A request of a choice that is kept as applied and ends unknown is not kept; an unknown
// outcome kept before its choice applied stays, and is answered only once a later choice replaces the applied one, as
// the choice's request may then have applied.
func (h *handler) record(m method, group string, o outcome) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := outcomeKey{m.id, group}
	kept := h.outcomes[key]
	switch {
	case o.applied && !sameChoice(kept.applied.id, o.id):
		kept.applied = o
	case !o.applied && !sameChoice(kept.applied.id, o.id) && !sameChoice(kept.unknown.id, o.id):
		kept.unknown = o
	}
	h.outcomes[key] = kept
}

// outcomeOf returns the outcome kept for the choice id of the group, if any; an applied one first.
func (h *handler) outcomeOf(m method, group, id string) (outcome, bool) {
	h.mu.Lock()
	kept := h.outcomes[outcomeKey{m.id, group}]
	h.mu.Unlock()
	switch {
	case sameChoice(kept.applied.id, id):
		return kept.applied, true
	case sameChoice(kept.unknown.id, id):
		return kept.unknown, true
	}
	return outcome{}, false
}

func sameChoice(kept, id string) bool { return kept != "" && hmac.Equal([]byte(kept), []byte(id)) }

// listed returns the choice id of a chosen request as the answer's group list offers it: as the group's entry while it
// is the group's current choice, otherwise named by its outcome.
func (h *handler) listed(m method, group, id string) funcapi.ParamOption {
	if g, running := findGroup(h.deps.Groups(), group); running && h.validChoice(m, g, id) {
		return funcapi.ParamOption{ID: id, Name: group}
	}
	o, ok := h.outcomeOf(m, group, id)
	switch {
	case !ok:
		return funcapi.ParamOption{ID: id, Name: group + staleEntry}
	case o.applied:
		return funcapi.ParamOption{ID: id, Name: group + appliedEntry}
	default:
		return funcapi.ParamOption{ID: id, Name: group + unknownEntry}
	}
}

// notCurrent answers a chosen request whose choice is not the group's current one, changing nothing: by the outcome of
// the choice's request when one is kept, otherwise as out of date. The row shows the member's current role.
func (h *handler) notCurrent(m method, g status.Group, id string) namedRow {
	role, epoch := localRole(g)
	named := namedRow{
		group:  g.Name,
		role:   role,
		epoch:  epoch,
		result: staleChoice,
		choice: funcapi.ParamOption{ID: id, Name: g.Name + staleEntry},
	}
	o, ok := h.outcomeOf(m, g.Name, id)
	switch {
	case !ok:
	case o.applied:
		named.result = fmt.Sprintf("%s, applied at %s; choose %s again to repeat it", o.result, utcTime(o.at), g.Name)
		named.choice.Name = g.Name + appliedEntry
	default:
		named.result = fmt.Sprintf("outcome unknown: the request ended at %s before the group answered, so it may have "+
			"applied; the role shown is current; check ha-status, or choose %s again to repeat it", utcTime(o.at), g.Name)
		named.choice.Name = g.Name + unknownEntry
	}
	return named
}

func utcTime(t time.Time) string { return t.UTC().Format(time.DateTime + " UTC") }
