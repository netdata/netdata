// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

const functionJobParameter = "__job"

type methodGenerationKind uint8

const (
	methodGenerationAgent methodGenerationKind = iota + 1
	methodGenerationShared
	methodGenerationInstance
)

type methodGeneration struct {
	id      string                            // generation identity
	module  string                            // owning collector module
	kind    methodGenerationKind              // method kind (agent / shared / instance)
	policy  collectorapi.InstancePolicy       // immutable job routing policy
	methods map[string]funcapi.FunctionConfig // method configs by method ID
	bundles map[string]*functionBundle        // stable handler bundles by job name; agent uses ""

	selectorMu  *sync.RWMutex // shared with module poll commits for multi-job gated methods
	cleanupOnce sync.Once     // releases this generation's bundle references once
}

func newMethodGeneration(
	id string,
	module string,
	kind methodGenerationKind,
	policy collectorapi.InstancePolicy,
	methods []funcapi.FunctionConfig,
	bundles map[string]*functionBundle,
) (result *methodGeneration, err error) {
	if id == "" || module == "" || len(methods) == 0 {
		return nil, errors.New("jobmgr Function method generation: invalid construction")
	}
	generation := &methodGeneration{
		id:      id,
		module:  module,
		kind:    kind,
		policy:  policy,
		methods: make(map[string]funcapi.FunctionConfig, len(methods)),
		bundles: make(map[string]*functionBundle, max(1, len(bundles))),
	}
	transferred := false
	defer func() {
		if transferred {
			return
		}
		result = nil
		err = errors.Join(err, generation.cleanup(context.Background()))
	}()
	for _, method := range methods {
		if method.ID == "" {
			return nil, errors.New("jobmgr Function method generation: empty method ID")
		}
		if _, exists := generation.methods[method.ID]; exists {
			return nil, errors.New("jobmgr Function method generation: duplicate method ID")
		}
		generation.methods[method.ID] = method
	}
	if kind == methodGenerationAgent {
		bundle := bundles[""]
		if len(bundles) != 1 || bundle == nil || bundle.kind != functionBundleAgent || bundle.module != module {
			return nil, errors.New("jobmgr Function method generation: invalid agent bundle")
		}
		if err := bundle.acquire(); err != nil {
			return nil, err
		}
		generation.bundles[""] = bundle
		transferred = true
		return generation, nil
	}
	if len(bundles) == 0 {
		return nil, errors.New("jobmgr Function method generation: no job bundles")
	}
	for name, bundle := range bundles {
		if name == "" ||
			bundle == nil ||
			bundle.kind != functionBundleJob ||
			bundle.job == nil ||
			bundle.job.Name() != name ||
			bundle.module != module {
			return nil, errors.New("jobmgr Function method generation: invalid job bundle")
		}
		if err := bundle.acquire(); err != nil {
			return nil, err
		}
		generation.bundles[name] = bundle
	}
	transferred = true
	return generation, nil
}

func (mg *methodGeneration) declaration() *HandlerGenerationDeclaration {
	return &HandlerGenerationDeclaration{
		ID:      mg.id,
		Handler: mg.handle,
		Cleanup: mg.cleanup,
	}
}

func (mg *methodGeneration) cleanup(ctx context.Context) error {
	mg.cleanupOnce.Do(func() {
		for _, bundle := range mg.bundles {
			bundle.release()
		}
	})
	return nil
}

func callMethodCleanup(ctx context.Context, handler funcapi.MethodHandler) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in Function handler Cleanup: %v", lifecycle.ErrTaskPanic, recovered)
		}
	}()
	handler.Cleanup(ctx)
	return nil
}

func (mg *methodGeneration) handle(ctx context.Context, input HandlerInput) (lifecycle.SealedResult, error) {
	method, ok := mg.methods[input.Method]
	if !ok {
		return functionErrorResult(404, "unknown method %q", input.Method)
	}
	if slices.Contains(input.Args, "info") {
		selectableJob := mg.sharedJobSelectable()
		boundInfo := !method.RawRequest && !selectableJob
		if boundInfo && method.DynamicInfo {
			boundInfo = mg.kind != methodGenerationAgent && len(mg.availableJobNames(method.ID)) == 0
		}
		bootstrapInfo := selectableJob && (!method.RawRequest || method.ManagedInfo) &&
			len(functionJobValues(input)) == 0
		if boundInfo || bootstrapInfo {
			return mg.infoResult(method)
		}
	}
	jobName, job, bundle, err := mg.resolveTarget(method, input)
	if err != nil {
		return functionResponseError(err)
	}
	return bundle.invoke(ctx, func(callCtx context.Context) (lifecycle.SealedResult, error) {
		return mg.invokeResolved(callCtx, input, method, jobName, job, bundle.handler)
	})
}

func (mg *methodGeneration) invokeResolved(
	ctx context.Context,
	input HandlerInput,
	method funcapi.FunctionConfig,
	jobName string,
	job collectorapi.RuntimeJob,
	handler funcapi.MethodHandler,
) (lifecycle.SealedResult, error) {
	if job != nil && !job.IsRunning() {
		return functionErrorResult(503, "job %q is not running", jobName)
	}
	if method.RawRequest {
		raw, ok := handler.(funcapi.RawMethodHandler)
		if !ok {
			return functionErrorResult(
				500,
				"module %q method %q requires raw request handling",
				mg.module,
				method.ID,
			)
		}
		response := raw.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method:      method.ID,
			Info:        slices.Contains(input.Args, "info"),
			Args:        slices.Clone(input.Args),
			Payload:     slices.Clone(input.Payload),
			ContentType: input.ContentType,
			Timeout:     input.Timeout,
			Permissions: input.Permissions,
			Source:      input.CallerSource,
		})
		if method.ManagedInfo && job != nil && !job.IsRunning() {
			return functionErrorResult(503, "job %q stopped during request", jobName)
		}
		return mg.responseResult(
			method,
			method.RequiredParams,
			response,
			method.ManagedInfo && slices.Contains(input.Args, "info"),
		)
	}

	params, err := handler.MethodParams(ctx, method.ID)
	if err != nil {
		return functionErrorResult(503, "method %q cannot provide parameters: %v", method.ID, err)
	}
	params = funcapi.MergeParamConfigs(method.RequiredParams, params)
	if slices.Contains(input.Args, "info") {
		if job != nil && !job.IsRunning() {
			return functionErrorResult(503, "job %q stopped during request", jobName)
		}
		return mg.responseResult(method, params, &funcapi.FunctionResponse{}, true)
	}
	payload := parseMethodPayload(input.Payload)
	arguments := parseMethodArguments(input.Args)
	if err := validateMethodParamValues(params, arguments, payload, jobName); err != nil {
		return functionErrorResult(400, "%v", err)
	}
	values := make(map[string][]string, len(params))
	for _, param := range params {
		values[param.ID] = methodParamValues(arguments, payload, param.ID)
	}
	resolved := funcapi.ResolveParams(params, values)
	if mg.sharedJobSelectable() {
		resolved[functionJobParameter] = funcapi.ResolvedParam{
			IDs: []string{jobName},
		}
	}
	response := handler.Handle(ctx, method.ID, resolved)
	if job != nil && !job.IsRunning() {
		return functionErrorResult(503, "job %q stopped during request", jobName)
	}
	return mg.responseResult(method, params, response, false)
}

func (mg *methodGeneration) resolveTarget(
	method funcapi.FunctionConfig,
	input HandlerInput,
) (string, collectorapi.RuntimeJob, *functionBundle, error) {
	switch mg.kind {
	case methodGenerationAgent:
		bundle := mg.bundles[""]
		return "", nil, bundle, nil
	case methodGenerationInstance:
		names := mg.availableJobNames(method.ID)
		if len(names) != 1 {
			return "", nil, nil, functionStatusError{
				status:  404,
				message: fmt.Sprintf("unknown function %q", method.ID),
			}
		}
		name := names[0]
		bundle := mg.bundles[name]
		return name, bundle.job, bundle, nil
	case methodGenerationShared:
		names := mg.availableJobNames(method.ID)
		if len(names) == 0 {
			return "", nil, nil, functionStatusError{
				status:  404,
				message: fmt.Sprintf("no %s instances available", mg.module),
			}
		}
		name := names[0]
		if mg.policy != collectorapi.InstancePolicySingle {
			values := functionJobValues(input)
			if len(values) > 1 {
				return "", nil, nil, functionStatusError{
					status:  400,
					message: "parameter '__job' expects a single value",
				}
			}
			if len(values) == 1 {
				name = values[0]
			}
		}
		bundle := mg.bundles[name]
		if bundle == nil || !slices.Contains(names, name) {
			return "", nil, nil, functionStatusError{
				status:  404,
				message: fmt.Sprintf("unknown job %q, available: %v", name, names),
			}
		}
		return name, bundle.job, bundle, nil
	}
	return "", nil, nil, errors.New("jobmgr Function method generation: invalid target")
}

func (mg *methodGeneration) availableJobNames(methodID string) []string {
	names := make([]string, 0, len(mg.bundles))
	if mg.selectorMu != nil {
		mg.selectorMu.RLock()
	}
	for name, bundle := range mg.bundles {
		if bundle.job != nil && bundle.available(methodID) && bundle.job.IsRunning() {
			names = append(names, name)
		}
	}
	if mg.selectorMu != nil {
		mg.selectorMu.RUnlock()
	}
	slices.Sort(names)
	return names
}

// sharedJobSelectable reports whether this shared-module generation exposes the
// __job instance selector, including when only one job is currently running.
func (mg *methodGeneration) sharedJobSelectable() bool {
	return mg.kind == methodGenerationShared && mg.policy != collectorapi.InstancePolicySingle
}

// withJobParam prepends the __job instance selector to params when this
// generation exposes it.
func (mg *methodGeneration) withJobParam(methodID string, params []funcapi.ParamConfig) []funcapi.ParamConfig {
	if !mg.sharedJobSelectable() {
		return params
	}
	result := make([]funcapi.ParamConfig, 0, len(params)+1)
	result = append(result, buildFunctionJobParam(mg.availableJobNames(methodID)))
	for _, param := range params {
		if param.ID != functionJobParameter {
			result = append(result, param)
		}
	}
	return result
}

type functionStatusError struct {
	status  int
	message string
}

func (err functionStatusError) Error() string { return err.message }

func functionResponseError(err error) (lifecycle.SealedResult, error) {
	var status functionStatusError
	if errors.As(err, &status) {
		return functionErrorResult(status.status, "%s", status.message)
	}
	return lifecycle.SealedResult{}, err
}

func (mg *methodGeneration) infoResult(method funcapi.FunctionConfig) (lifecycle.SealedResult, error) {
	return mg.responseResult(method, method.RequiredParams, &funcapi.FunctionResponse{}, true)
}

func (mg *methodGeneration) responseResult(
	method funcapi.FunctionConfig,
	params []funcapi.ParamConfig,
	response *funcapi.FunctionResponse,
	info bool,
) (lifecycle.SealedResult, error) {
	if response == nil {
		return functionErrorResult(500, "module returned nil response")
	}
	if response.RawResponse != nil {
		status, ok := rawResponseStatus(response)
		if !ok {
			return functionErrorResult(500, "module returned invalid raw response status")
		}
		return functionJSONResult(status, response.RawResponse, response.Expiry)
	}
	status := response.Status
	if status == 0 {
		status = 200
	}
	if status < 100 || status > 599 {
		return functionErrorResult(500, "module returned invalid status %d", status)
	}
	if status >= 400 {
		return functionErrorResult(status, "%s", response.Message)
	}
	if len(response.RequiredParams) != 0 {
		params = funcapi.MergeParamConfigs(params, response.RequiredParams)
	}
	params = mg.withJobParam(method.ID, params)
	if err := funcapi.ValidateFocusParams(params); err != nil {
		return functionErrorResult(500, "module returned invalid focus metadata: %v", err)
	}
	help := response.Help
	if info && help == "" {
		help = method.Help
		if help == "" {
			help = fmt.Sprintf("%s %s data function", mg.module, method.ID)
		}
	}
	payload := map[string]any{
		"v": 3, "update_every": max(method.UpdateEvery, 1), "status": status,
		"type":        functionResponseType(response.ResponseType, method.ResponseType),
		"has_history": method.HasHistory, "help": help,
		"accepted_params": acceptedMethodParams(params, method.AcceptedParams),
		"required_params": requiredMethodParams(params),
	}
	if info {
		if presentation := method.Presentation(); presentation != nil {
			payload["presentation"] = presentation
		}
		return functionJSONResult(status, payload, response.Expiry)
	}
	if response.Columns != nil {
		payload["columns"] = response.Columns
	}
	if response.Data != nil {
		payload["data"] = response.Data
	}
	if response.DefaultSortColumn != "" {
		payload["default_sort_column"] = response.DefaultSortColumn
	}
	if len(response.Charts) != 0 {
		payload["charts"] = response.Charts
	}
	if len(response.DefaultCharts) != 0 {
		payload["default_charts"] = response.DefaultCharts.Build()
	}
	if len(response.GroupBy) != 0 {
		payload["group_by"] = response.GroupBy
	}
	return functionJSONResult(status, payload, response.Expiry)
}

func functionErrorResult(status int, format string, arguments ...any) (lifecycle.SealedResult, error) {
	return functionJSONResult(status, map[string]any{
		"status": status, "errorMessage": fmt.Sprintf(format, arguments...),
	}, 0)
}

func functionJSONResult(status int, payload any, expiry int64) (lifecycle.SealedResult, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return lifecycle.SealedResult{}, err
	}
	result, err := lifecycle.NewSealedResult(status, "application/json", encoded)
	return result.WithExpiry(expiry), err
}

func rawResponseStatus(response *funcapi.FunctionResponse) (int, bool) {
	value, present := response.RawResponse["status"]
	if !present {
		return 200, true
	}
	if status, ok := value.(int); ok {
		return status, true
	}
	if response.Expiry > 0 {
		// JSON integers can also be represented by json.Number or a named integer
		// type. Read the status alone to avoid scanning large response tables.
		encoded, err := json.Marshal(value)
		if err != nil {
			return 0, false
		}
		n, err := strconv.ParseFloat(string(encoded), 64)
		if err != nil || n < 100 || n > 599 || n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	}
	// Preserve the status fallback of raw handlers that use the default expiry.
	switch value := value.(type) {
	case int64:
		return int(value), true
	case float64:
		return int(value), true
	default:
		return 200, true
	}
}

func functionResponseType(responseType, methodType string) string {
	if responseType != "" {
		return responseType
	}
	if methodType != "" {
		return methodType
	}
	return "table"
}

func functionJobValues(input HandlerInput) []string {
	return methodParamValues(parseMethodArguments(input.Args), parseMethodPayload(input.Payload), functionJobParameter)
}

func parseMethodPayload(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	return payload
}

func parseMethodArguments(arguments []string) map[string][]string {
	params := make(map[string][]string)
	for _, argument := range arguments {
		if argument == "info" {
			continue
		}
		parts := strings.SplitN(argument, ":", 2)
		if len(parts) != 2 {
			parts = strings.SplitN(argument, "=", 2)
		}
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			continue
		}
		params[parts[0]] = append(params[parts[0]], splitMethodCSV(parts[1])...)
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

func splitMethodCSV(value string) []string {
	return slices.DeleteFunc(strings.Split(value, ","), func(s string) bool {
		return s == ""
	})
}

func methodParamValues(arguments map[string][]string, payload map[string]any, key string) []string {
	if values := arguments[key]; len(values) != 0 {
		return values
	}
	if selections, ok := payload["selections"].(map[string]any); ok {
		if values := methodValueStrings(selections[key]); len(values) != 0 {
			return values
		}
	}
	return methodValueStrings(payload[key])
}

func methodValueStrings(value any) []string {
	switch typed := value.(type) {
	case string:
		if typed != "" {
			return []string{typed}
		}
	case []any:
		values := make([]string, 0, len(typed))
		for _, value := range typed {
			if text, ok := value.(string); ok && text != "" {
				values = append(values, text)
			}
		}
		return values
	case []string:
		return slices.DeleteFunc(slices.Clone(typed), func(value string) bool {
			return value == ""
		})
	}
	return nil
}

func validateMethodParamValues(
	params []funcapi.ParamConfig,
	arguments map[string][]string,
	payload map[string]any,
	jobName string,
) error {
	for _, param := range params {
		values := methodParamValues(arguments, payload, param.ID)
		if len(values) == 0 {
			continue
		}
		if param.Selection == funcapi.ParamSelect && len(values) > 1 {
			return fmt.Errorf("parameter %q expects a single value", param.ID)
		}
		allowed := make(map[string]struct{}, len(param.Options))
		for _, option := range param.Options {
			if option.ID != "" && !option.Disabled {
				allowed[option.ID] = struct{}{}
			}
		}
		for _, value := range values {
			if _, ok := allowed[value]; !ok {
				if jobName == "" {
					return fmt.Errorf("parameter %q option %q is not supported", param.ID, value)
				}
				return fmt.Errorf("parameter %q option %q is not supported by job %q", param.ID, value, jobName)
			}
		}
	}
	return nil
}

func buildFunctionJobParam(jobs []string) funcapi.ParamConfig {
	options := make([]funcapi.ParamOption, 0, max(1, len(jobs)))
	for index, job := range jobs {
		options = append(options, funcapi.ParamOption{
			ID:      job,
			Name:    job,
			Default: index == 0,
		})
	}
	if len(options) == 0 {
		options = append(options, funcapi.ParamOption{
			Name:     "(No instances configured)",
			Disabled: true,
		})
	}
	return funcapi.ParamConfig{
		ID:         functionJobParameter,
		Name:       "Instance",
		Help:       "Select which instance to query",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

func acceptedMethodParams(params []funcapi.ParamConfig, extra []string) []string {
	accepted := make([]string, 0, len(params)+len(extra))
	for _, param := range params {
		if !slices.Contains(accepted, param.ID) {
			accepted = append(accepted, param.ID)
		}
	}
	for _, name := range extra {
		if !slices.Contains(accepted, name) {
			accepted = append(accepted, name)
		}
	}
	return accepted
}

func requiredMethodParams(params []funcapi.ParamConfig) []map[string]any {
	required := make([]map[string]any, 0, len(params))
	for _, param := range params {
		required = append(required, param.RequiredParam())
	}
	return required
}
