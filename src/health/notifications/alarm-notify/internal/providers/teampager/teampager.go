// SPDX-License-Identifier: GPL-3.0-or-later

package teampager

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	notifyevent "github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/event"
	"github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/httpclient"
	notifymsg "github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/message"

	configfield "github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/config/field"
)

type teampagerEvent struct {
	Summary  string `json:"summary"`
	Message  string `json:"message"`
	DedupKey string `json:"dedupKey"`
	Status   string `json:"status"`
}

func (dst Config) validate() error {
	for _, field := range []struct{ name, value string }{{"url", dst.URL}, {"webhook_key", dst.WebhookKey}} {
		reference, err := dst.Secrets.IsReference(field.value)
		if err != nil {
			return fmt.Errorf("teampager %s: %w", field.name, err)
		}
		if !reference {
			if err := validateField(field.name, field.value); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateField(name, value string) error {
	if name == "url" {
		return configfield.URL(value)
	}
	return configfield.Token(value, "teampager", "webhook_key")
}

func renderTeamPager(event notifyevent.Event) teampagerEvent {
	status := "firing"
	if event.Status == "CLEAR" {
		status = "resolved"
	}
	return teampagerEvent{
		Summary: event.Node + " " + event.Status + ": " + event.Summary,
		Message: notifymsg.PlainText(event, true), DedupKey: dedupKey(event.IncidentID), Status: status,
	}
}

// TeamPager accepts trimmed keys of up to 256 characters without control characters.
func dedupKey(incidentID string) string {
	key := "netdata-" + incidentID
	if len(key) <= 256 && strings.TrimSpace(key) == key && strings.IndexFunc(key, unicode.IsControl) == -1 {
		return key
	}
	return fmt.Sprintf("netdata-%x", sha256.Sum256([]byte(incidentID)))
}

func (s *Sender) Send(ctx context.Context, event notifyevent.Event) error {
	dst := s.cfg
	for _, field := range []struct {
		name  string
		value *string
	}{{"url", &dst.URL}, {"webhook_key", &dst.WebhookKey}} {
		value, err := dst.Secrets.Resolve(ctx, *field.value)
		if err != nil {
			return fmt.Errorf("teampager %s: %w", field.name, err)
		}
		if err := validateField(field.name, value); err != nil {
			return err
		}
		*field.value = value
	}
	headers := http.Header{"X-Webhook-Key": {dst.WebhookKey}}
	response, err := httpclient.PostJSON(ctx, s.client, "teampager", dst.URL, headers, renderTeamPager(event))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("teampager returned HTTP %d", response.StatusCode)
	}
	return nil
}
