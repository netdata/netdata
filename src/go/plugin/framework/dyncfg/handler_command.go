// SPDX-License-Identifier: GPL-3.0-or-later

package dyncfg

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

// Prepare performs rejection-capable work that the exposed entry calls for now.
// The component can replace the entry before Apply, for example when it loads a
// file or a pipeline reports its status. Apply adopts the command into the entry
// that it finds, so it must run on the component's serialized state owner.
func (h *Handler[C]) Prepare(fn Function) (PreparedCommand, error) {
	if fn.Context() != nil && fn.Context().Err() != nil {
		return nil, context.Cause(fn.Context())
	}
	command := fn.Command()
	key, name, ok := h.cb.ExtractKey(fn)
	var expected *Entry[C]
	if ok {
		expected, _ = h.exposed.LookupByKey(key)
	}
	reject := func(code int, message string) (PreparedCommand, error) {
		return &preparedHandlerCommand{
			apply: func() (AppliedCommand, error) {
				current, _ := h.exposed.LookupByKey(key)
				return h.rejectedResult(fn, current, code, message), nil
			},
		}, nil
	}
	if command == CommandAdd {
		if code, message := h.addRejection(fn); code != 0 {
			return reject(code, message)
		}
	} else {
		if !ok {
			return reject(400, "invalid config ID format.")
		}
		if expected == nil {
			return reject(404, "config not found.")
		}
	}
	var next C
	var activation PreparedActivation[C]
	switch command {
	case CommandAdd, CommandUpdate:
		if err := fn.ValidateHasPayload(); err != nil {
			return reject(400, err.Error())
		}
		var err error
		next, err = h.cb.ParseAndValidate(fn, name)
		if err != nil {
			return reject(callbackErrorCode(err, 400), err.Error())
		}
		if next.ExposedKey() != key {
			return reject(400, "configuration identity differs from the requested name.")
		}
		if command == CommandAdd && h.cb.ConfigType(next) != ConfigTypeJob {
			return reject(
				405,
				fmt.Sprintf(
					"adding configurations of type '%s' is not supported, only 'job' configurations can be added.",
					h.cb.ConfigType(next),
				),
			)
		}
		if err := h.ValidateConfigCreate(next, StatusAccepted); err != nil {
			return reject(
				400,
				fmt.Sprintf("configuration cannot be represented in the plugins.d CONFIG protocol: %v", err),
			)
		}
	case CommandEnable, CommandDisable, CommandRemove:
	default:
		return reject(501, fmt.Sprintf("Command '%s' is not implemented.", command))
	}
	if code, message := h.checkPolicy(command, expected); code != 0 {
		return reject(code, message)
	}
	if command == CommandUpdate && expected.Status != StatusDisabled && !alreadyAdopted(expected, next) {
		var err error
		activation, err = h.cb.PrepareUpdate(fn, next)
		if err != nil {
			return reject(callbackErrorCode(err, 422), err.Error())
		}
		if activation == nil {
			return nil, errors.New("dyncfg: update preparation returned no activation")
		}
	}
	dispose := func() {
		if activation != nil {
			activation.Dispose()
			activation = nil
		}
	}
	return &preparedHandlerCommand{dispose: dispose, apply: func() (AppliedCommand, error) {
		current, _ := h.exposed.LookupByKey(key)
		if code, message := h.checkPolicy(command, current); code != 0 {
			return h.rejectedResult(fn, current, code, message), nil
		}
		if command == CommandEnable || command == CommandDisable {
			h.SyncDecision(fn)
		}
		switch command {
		case CommandAdd:
			if current != nil {
				h.cb.Stop(current.Cfg)
				// Replay may replace a waiting file config with a different origin key.
				h.waitGate.replace(current.Cfg, next)
				if current.Cfg.SourceType() == "dyncfg" {
					h.seen.Remove(current.Cfg)
				}
			}
			h.seen.Add(next)
			h.exposed.Add(&Entry[C]{
				Cfg:    next,
				Status: StatusAccepted,
			})
			result := handlerCommandResult(fn, 202, "")
			result.Notifications = []Notification{
				{Kind: NotificationCreate, Config: h.configCreateOpts(next, StatusAccepted)},
			}
			return result, nil
		case CommandEnable:
			return h.applyEnable(fn, current)
		case CommandDisable:
			if current.Status != StatusDisabled {
				h.cb.Stop(current.Cfg)
			}
			entry := &Entry[C]{
				Cfg:    current.Cfg,
				Status: StatusDisabled,
			}
			h.exposed.Add(entry)
			if current.Status != StatusDisabled {
				h.cb.OnStatusChange(entry, current.Status, fn)
			}
			return h.statusResult(fn, entry.Cfg, entry.Status, 200), nil
		case CommandRemove:
			h.cb.Stop(current.Cfg)
			h.waitGate.clearIfMatch(h.waitGate.keyFor(current.Cfg))
			h.seen.Remove(current.Cfg)
			h.exposed.Remove(current.Cfg)
			result := handlerCommandResult(fn, 200, "")
			result.Notifications = []Notification{{Kind: NotificationDelete, ID: h.cb.ConfigID(current.Cfg)}}
			return result, nil
		case CommandUpdate:
			// A job with this content may have failed since Prepare. It starts again, as with ENABLE.
			failedSince := activation == nil && current.Status == StatusFailed && sameContent(current, next)
			if alreadyAdopted(current, next) || failedSince {
				return h.applyEnable(fn, current)
			}
			var published func()
			status, code := StatusDisabled, 200
			if current.Status != StatusDisabled {
				if activation == nil {
					return h.rejectedResult(
						fn, current, 409, "configuration changed during preparation; retry the command."), nil
				}
				var err error
				published, err = activation.Accept(current.Cfg)
				if err != nil {
					return AppliedCommand{}, err
				}
				activation = nil // Successful acceptance transfers ownership to the component.
				status, code = StatusAccepted, 202
			}
			if current.Cfg.SourceType() == "dyncfg" {
				h.seen.Remove(current.Cfg)
			}
			h.seen.Add(next)
			entry := &Entry[C]{
				Cfg:     next,
				Status:  status,
				Enabled: status != StatusDisabled,
			}
			h.exposed.Add(entry)
			h.cb.OnStatusChange(entry, current.Status, fn)
			result := h.statusResult(fn, next, status, code)
			result.Published = published
			if current.Cfg.SourceType() != "dyncfg" {
				result.Notifications = append(
					[]Notification{{Kind: NotificationCreate, Config: h.configCreateOpts(next, status)}},
					result.Notifications...)
			}
			return result, nil
		}
		return AppliedCommand{}, errors.New("dyncfg: invalid prepared command")
	}}, nil
}

// applyEnable starts the entry unless it already runs or is about to.
func (h *Handler[C]) applyEnable(fn Function, current *Entry[C]) (AppliedCommand, error) {
	if current.Status == StatusRunning {
		return h.statusResult(fn, current.Cfg, StatusRunning, 200), nil
	}
	if current.Status == StatusAccepted && current.Enabled {
		return h.statusResult(fn, current.Cfg, StatusAccepted, 202), nil
	}
	published, err := h.cb.Enable(current.Cfg)
	if err != nil {
		return AppliedCommand{}, err
	}
	entry := &Entry[C]{
		Cfg:     current.Cfg,
		Status:  StatusAccepted,
		Enabled: true,
	}
	h.exposed.Add(entry)
	h.cb.OnStatusChange(entry, current.Status, fn)
	result := h.statusResult(fn, entry.Cfg, entry.Status, 202)
	result.Published = published
	return result, nil
}

// checkPolicy tells why the entry does not allow the command. The code is 0 when it does.
func (h *Handler[C]) checkPolicy(command Command, entry *Entry[C]) (code int, message string) {
	if entry == nil {
		if command == CommandAdd {
			return 0, ""
		}
		return 404, "config not found."
	}
	switch command {
	case CommandUpdate:
		if entry.Status == StatusAccepted && !entry.Enabled {
			return 403, "updating is not allowed in 'accepted' state."
		}
	case CommandEnable:
		switch entry.Status {
		case StatusAccepted, StatusDisabled, StatusFailed, StatusRunning:
		default:
			return 405, fmt.Sprintf("enabling is not allowed in '%s' state.", entry.Status)
		}
	case CommandRemove:
		if entry.Cfg.SourceType() != "dyncfg" {
			return 405, fmt.Sprintf(
				"removing configurations of source type '%s' is not supported, only 'dyncfg' configurations can be removed.",
				entry.Cfg.SourceType(),
			)
		}
		if h.cb.ConfigType(entry.Cfg) != ConfigTypeJob {
			return 405, fmt.Sprintf(
				"removing configurations of type '%s' is not supported, only 'job' configurations can be removed.",
				h.cb.ConfigType(entry.Cfg),
			)
		}
	}
	return 0, ""
}

// alreadyAdopted reports whether the entry already runs with this content, or is about to.
func alreadyAdopted[C Config](entry *Entry[C], next C) bool {
	return (entry.Status == StatusRunning || entry.Status == StatusAccepted && entry.Enabled) && sameContent(entry, next)
}

// sameContent ignores who saved the configuration. A file with this content still needs the conversion to DynCfg.
func sameContent[C Config](entry *Entry[C], next C) bool {
	return entry.Cfg.SourceType() == "dyncfg" && entry.Cfg.Hash() == next.Hash()
}

// rejectedResult leaves the entry as it is and reports its status.
func (h *Handler[C]) rejectedResult(fn Function, entry *Entry[C], code int, message string) AppliedCommand {
	result := handlerCommandResult(fn, code, message)
	if entry != nil {
		result.Notifications = []Notification{h.statusNotification(entry.Cfg, entry.Status)}
	}
	return result
}

func handlerCommandResult(fn Function, code int, message string) AppliedCommand {
	return AppliedCommand{
		Result: Result{
			UID:         fn.UID(),
			Code:        code,
			ContentType: "application/json",
			Payload:     string(functions.BuildJSONPayload(code, message)),
		},
	}
}
func (h *Handler[C]) statusNotification(cfg C, status Status) Notification {
	return Notification{
		Kind:   NotificationStatus,
		ID:     h.cb.ConfigID(cfg),
		Status: status,
	}
}
func (h *Handler[C]) statusResult(fn Function, cfg C, status Status, code int) AppliedCommand {
	result := handlerCommandResult(fn, code, "")
	result.Notifications = []Notification{h.statusNotification(cfg, status)}
	return result
}

type preparedHandlerCommand struct {
	mu       sync.Mutex
	consumed bool
	apply    func() (AppliedCommand, error)
	dispose  func()
}

func (p *preparedHandlerCommand) take() (func() (AppliedCommand, error), func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.consumed {
		return nil, nil, errors.New("dyncfg: prepared command consumed")
	}
	p.consumed = true
	apply, dispose := p.apply, p.dispose
	p.apply = nil
	p.dispose = nil
	return apply, dispose, nil
}
func (p *preparedHandlerCommand) Apply(ctx context.Context) (AppliedCommand, error) {
	apply, dispose, err := p.take()
	if err != nil {
		return AppliedCommand{}, err
	}
	if dispose != nil {
		defer dispose()
	}
	if ctx == nil {
		return AppliedCommand{}, errors.New("dyncfg: nil apply context")
	}
	if ctx.Err() != nil {
		return AppliedCommand{}, context.Cause(ctx)
	}
	return apply()
}
func (p *preparedHandlerCommand) Dispose(context.Context) error {
	_, dispose, err := p.take()
	if err != nil {
		return err
	}
	if dispose != nil {
		dispose()
	}
	return nil
}
