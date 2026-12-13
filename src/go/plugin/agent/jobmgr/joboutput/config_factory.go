// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	secretconfig "github.com/netdata/netdata/go/plugins/plugin/agent/secrets"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"gopkg.in/yaml.v2"
)

type ConfigModuleFactoryConfig struct {
	Modules ModuleCatalog                // registry of module creators to look up by name
	Configs *secretconfig.ConfigResolver // run-scoped config interpretation shared with dependencies
}

type configModule interface {
	GetBase() *collectorapi.Base
	Init(context.Context) error
	Check(context.Context) error
	Cleanup(context.Context)
	Configuration() any
}

// ConfigModuleFactory builds short-lived throwaway collector modules used to
// validate a config and render its effective configuration. Every constructed
// module is cleaned before the call returns.
type ConfigModuleFactory struct {
	config ConfigModuleFactoryConfig
	logger *logger.Logger
}

func NewConfigModuleFactory(config ConfigModuleFactoryConfig) (*ConfigModuleFactory, error) {
	if config.Modules == nil || config.Configs == nil {
		return nil, errors.New("job output: incomplete config-module factory configuration")
	}
	return &ConfigModuleFactory{
		config: config,
		logger: logger.New().With(slog.String("component", "config module factory")),
	}, nil
}

func (cmf *ConfigModuleFactory) Configuration(
	ctx context.Context,
	config confgroup.Config,
) (payload []byte, err error) {
	if ctx == nil || config == nil {
		return nil, errors.New("job output: invalid config-module configuration request")
	}
	probe, err := cmf.construct(config.Module())
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, probe.cleanup(context.WithoutCancel(ctx)))
	}()
	if err = applyConfigModuleRaw(config, probe.module); err != nil {
		return nil, fmt.Errorf("job output: applying raw configuration: %w", err)
	}
	value := probe.module.Configuration()
	if value == nil {
		return nil, errors.New("job output: collector does not provide configuration")
	}
	payload, err = json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("job output: marshaling configuration: %w", err)
	}
	return withCarriedKeys(payload, config), nil
}

// CarriedKeys returns the job configuration keys that DynCfg get returns from
// the job's own configuration rather than the collector's: framework options
// that no collector configuration has a field for. A configuration form
// property under one of these keys needs no collector field.
func CarriedKeys() []string { return []string{ownershipunit.OptionKey} }

// withCarriedKeys adds the job's carried keys (CarriedKeys), with the values
// the job has after module defaults, to the configuration a collector
// returns. Without them a DynCfg form that saves what get returned would drop
// them; for ha, the job would stop being shared. A key the collector's
// configuration already has, or a value JSON cannot hold (such as NaN, which
// the option rejects anyway), is left out. A payload that is not an object
// is returned unchanged.
func withCarriedKeys(payload []byte, config confgroup.Config) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return payload
	}
	// Appending keeps the collector's field order, which the form follows.
	body := bytes.TrimRight(payload, " \t\r\n")
	out := bytes.Clone(body[:len(body)-1])
	added := false
	for _, key := range CarriedKeys() {
		option := config.Get(key)
		if _, ok := fields[key]; ok || option == nil {
			continue
		}
		value, err := json.Marshal(jsonCompatible(option))
		if err != nil {
			continue
		}
		name, _ := json.Marshal(key)
		if len(fields) > 0 || added {
			out = append(out, ',')
		}
		out = append(append(append(out, name...), ':'), value...)
		added = true
	}
	if !added {
		return payload
	}
	return append(out, '}')
}

// jsonCompatible turns the mappings YAML decodes (map[any]any) into
// map[string]any, recursively, so that the value marshals as JSON.
func jsonCompatible(v any) any {
	switch v := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(v))
		for k, e := range v {
			m[fmt.Sprint(k)] = jsonCompatible(e)
		}
		return m
	case map[string]any:
		m := make(map[string]any, len(v))
		for k, e := range v {
			m[k] = jsonCompatible(e)
		}
		return m
	case []any:
		s := make([]any, len(v))
		for i, e := range v {
			s[i] = jsonCompatible(e)
		}
		return s
	default:
		return v
	}
}

func (cmf *ConfigModuleFactory) Test(ctx context.Context, config confgroup.Config) (err error) {
	if ctx == nil || config == nil {
		return errors.New("job output: invalid config-module test")
	}
	probe, err := cmf.construct(config.Module())
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, probe.cleanup(context.WithoutCancel(ctx)))
	}()
	redactLifecycle, err := cmf.applyResolved(ctx, config, probe.module)
	probe.redact = redactLifecycle
	if err != nil {
		return err
	}
	if err := cmf.checkNamedDependencies(config); err != nil {
		return err
	}
	probe.module.GetBase().Logger = cmf.moduleLogger(config, redactLifecycle)
	if err := probe.module.Init(ctx); err != nil {
		if redactLifecycle {
			err = redactResolvedLifecycleError(err)
		}
		return fmt.Errorf("job output: collector initialization: %w", err)
	}
	operation := probe.module.Check
	phase := "check"
	if testable, ok := probe.module.(dyncfg.Testable); ok {
		operation = testable.Test
		phase = "test"
	}
	if err := operation(ctx); err != nil {
		if redactLifecycle {
			err = redactResolvedLifecycleError(err)
		}
		return fmt.Errorf("job output: collector %s: %w", phase, err)
	}
	return nil
}

// Validate checks the available configuration fields without resolving secrets
// or acquiring dependencies. Reference values are checked during activation.
func (cmf *ConfigModuleFactory) Validate(ctx context.Context, config confgroup.Config) (err error) {
	if ctx == nil || config == nil {
		return errors.New("job output: invalid config-module validation")
	}
	probe, err := cmf.construct(config.Module())
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, probe.cleanup(context.WithoutCancel(ctx)))
	}()
	defer func() { err = withJobConfigFailure(err, "configuration", "") }()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = withJobConfigFailure(invalidJobConfiguration(errors.New(
				"job output: applying configuration panicked",
			)), "configuration", "panic")
		}
		if probe.redact {
			err = redactResolvedLifecycleError(err)
		}
	}()
	value, references, err := cmf.config.Configs.CloneForValidation(config)
	probe.redact = references
	if err != nil {
		return err
	}
	if probe.redact && probe.module.GetBase() != nil {
		probe.module.GetBase().Logger = cmf.moduleLogger(config, true)
	}
	return applyConfigModuleValue(value, probe.module, probe.redact)
}

func (cmf *ConfigModuleFactory) construct(module string) (probe constructedConfigModule, err error) {
	if cmf == nil || module == "" {
		return constructedConfigModule{}, errors.New("job output: invalid config-module construction")
	}
	creator, ok := cmf.config.Modules.Lookup(module)
	if !ok {
		return constructedConfigModule{}, fmt.Errorf("job output: module %q is not registered", module)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in config-module construction: %v", lifecycle.ErrTaskPanic, recovered)
		}
	}()
	var constructed configModule
	if creator.CreateV2 != nil {
		constructed = creator.CreateV2()
	} else if creator.Create != nil {
		constructed = creator.Create()
	} else {
		return constructedConfigModule{}, fmt.Errorf("job output: module %q has no collector creator", module)
	}
	if constructed == nil {
		return constructedConfigModule{}, fmt.Errorf("job output: module %q returned a nil config module", module)
	}
	return constructedConfigModule{
		module: constructed,
	}, nil
}

func (cmf *ConfigModuleFactory) applyResolved(
	ctx context.Context,
	config confgroup.Config,
	module any,
) (redactLifecycle bool, resultErr error) {
	redactLifecycle, _, resultErr = cmf.applyResolvedInternal(ctx, config, module, false)
	return redactLifecycle, resultErr
}

func (cmf *ConfigModuleFactory) applyResolvedWithSnapshot(
	ctx context.Context,
	config confgroup.Config,
	module any,
) (
	redactLifecycle bool,
	snapshot secretresolver.AtomicScopeSnapshot,
	resultErr error,
) {
	return cmf.applyResolvedInternal(ctx, config, module, true)
}

func (cmf *ConfigModuleFactory) applyResolvedInternal(
	ctx context.Context,
	config confgroup.Config,
	module any,
	captureSnapshot bool,
) (
	redactLifecycle bool,
	snapshot secretresolver.AtomicScopeSnapshot,
	resultErr error,
) {
	defer func() { resultErr = withJobConfigFailure(resultErr, "configuration", "") }()
	hasReferences := false
	defer func() {
		if recovered := recover(); recovered != nil {
			snapshot = nil
			if hasReferences {
				redactLifecycle = true
				resultErr = withJobConfigFailure(invalidJobConfiguration(errors.New(
					"job output: applying resolved configuration failed; details redacted",
				)), "configuration", "panic")
				return
			}
			redactLifecycle = false
			resultErr = withJobConfigFailure(invalidJobConfiguration(
				errors.New("job output: applying configuration panicked"),
			), "configuration", "panic")
		}
	}()
	resolveCtx := logger.ContextWithLogger(
		ctx,
		cmf.logger.With(slog.String("collector", config.Module()), slog.String("job", config.Name())),
	)
	resolved, references, snapshot, err := cmf.config.Configs.Resolve(resolveCtx, config, captureSnapshot)
	hasReferences = references
	if err != nil {
		err = fmt.Errorf("job output: resolving configuration secrets: %w", err)
		if hasReferences {
			return true, nil, redactResolvedLifecycleError(err)
		}
		return false, nil, err
	}
	if hasReferences {
		if configured, ok := module.(interface{ GetBase() *collectorapi.Base }); ok && configured.GetBase() != nil {
			configured.GetBase().Logger = cmf.moduleLogger(config, true)
		}
	}
	if err := applyConfigModuleValue(resolved, module, hasReferences); err != nil {
		return hasReferences, nil, err
	}
	return hasReferences, snapshot, nil
}

func applyConfigModuleValue(value any, module any, hasReferences bool) error {
	payload, err := yaml.Marshal(value)
	if err != nil {
		return invalidJobConfiguration(
			fmt.Errorf("job output: marshaling configuration: %w", err),
		)
	}
	if len(payload) > secretresolver.MaximumAtomicResolvedBytes {
		return invalidJobConfiguration(
			withJobConfigFailure(
				errors.New("job output: serialized configuration exceeds maximum size"),
				"configuration",
				"result_limit",
			),
		)
	}
	if err := yaml.Unmarshal(payload, module); err != nil {
		if hasReferences {
			return invalidJobConfiguration(
				errors.New("job output: applying resolved configuration failed; details redacted"),
			)
		}
		return invalidJobConfiguration(
			fmt.Errorf("job output: applying configuration: %w", err),
		)
	}
	return nil
}

func (cmf *ConfigModuleFactory) moduleLogger(config confgroup.Config, redact bool) *logger.Logger {
	log := cmf.logger.With(
		slog.String("collector", config.Module()),
		slog.String("job", config.Name()),
	)
	if !redact {
		return log
	}
	return log.WithMessageSanitizer(jobruntime.LifecycleLogMessageSanitizer(redactResolvedLifecycleError))
}

type constructedConfigModule struct {
	module configModule
	redact bool
	once   sync.Once
	err    error
}

func (ccm *constructedConfigModule) cleanup(ctx context.Context) error {
	if ccm == nil || ccm.module == nil {
		return nil
	}
	ccm.once.Do(func() {
		ccm.err = callJobLifecycle(
			"config-module Cleanup",
			func() error {
				ccm.module.Cleanup(ctx)
				return nil
			},
		)
		if ccm.redact {
			ccm.err = redactResolvedLifecycleError(ccm.err)
		}
	})
	return ccm.err
}

func applyConfigModuleRaw(config confgroup.Config, module configModule) error {
	payload, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(payload, module)
}
