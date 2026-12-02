/*
2024 NVIDIA CORPORATION & AFFILIATES
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package configuration

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strconv"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/record"
	execUtils "k8s.io/utils/exec"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	"github.com/Mellanox/nic-configuration-operator/pkg/dms"
	"github.com/Mellanox/nic-configuration-operator/pkg/dmscli"
	"github.com/Mellanox/nic-configuration-operator/pkg/nvconfig"
	"github.com/Mellanox/nic-configuration-operator/pkg/spectrumx"
	"github.com/Mellanox/nic-configuration-operator/pkg/types"
)

// ConfigurationManager contains logic for configuring NIC devices on the host
type ConfigurationManager interface {
	// ValidateDeviceNvSpec will validate device's non-volatile spec against already applied configuration on the host
	// returns bool - nv config update required
	// returns bool - reboot required
	// returns []string - sorted, deduped param names that are part of the desired spec but hidden on
	//   the device (absent from NextBootConfig). These cannot be applied and surface as PartiallyApplied
	//   in the final ConfigUpdateInProgress condition.
	// returns error - there are errors in device's spec
	ValidateDeviceNvSpec(ctx context.Context, device *v1alpha1.NicDevice) (bool, bool, []string, error)
	// ApplyNVConfiguration calculates device's missing nv spec configuration and applies it to the device on the host
	// returns *ConfigurationApplyResult - result of the apply operation
	// returns error - there were errors while applying nv configuration
	ApplyNVConfiguration(ctx context.Context, device *v1alpha1.NicDevice, options *types.ConfigurationOptions) (*types.ConfigurationApplyResult, error)
	// ApplyRuntimeConfiguration calculates device's missing runtime spec configuration and applies it to the device on the host
	// returns *RuntimeConfigurationApplyResult - result of the apply operation
	// returns error - there were errors while applying runtime configuration
	ApplyRuntimeConfiguration(ctx context.Context, device *v1alpha1.NicDevice) (*types.RuntimeConfigurationApplyResult, error)
	// ResetNicFirmware resets NIC's firmware
	// Operation can be long, required context to be able to terminate by timeout
	// IB devices need to communicate with other nodes for confirmation
	// return err - there were errors while resetting NIC firmware
	ResetNicFirmware(ctx context.Context, device *v1alpha1.NicDevice) error
}

type configurationManager struct {
	configurationUtils     ConfigurationUtils
	configValidation       configValidation
	nvConfigUtils          nvconfig.NVConfigUtils
	systemConfParams       nvconfig.SystemConfParamsProvider
	spectrumXConfigManager spectrumx.SpectrumXManager
	execInterface          execUtils.Interface
}

// contextualNVConfigBatchSetter is an optional extension implemented by the built-in NVConfig
// utility. Keeping it separate preserves the public NVConfigUtils contract for library consumers.
type contextualNVConfigBatchSetter interface {
	SetNvConfigParametersBatchWithContext(
		ctx context.Context,
		port v1alpha1.NicDevicePortSpec,
		params map[string]string,
		withDefault bool,
		force bool,
	) (types.ApplyStatus, error)
}

// ValidateDeviceNvSpec will validate device's non-volatile spec against already applied configuration on the host
// returns bool - nv config update required
// returns bool - reboot required
// returns []string - desired params that are hidden on the device (absent from NextBootConfig); sorted, deduped
// returns error - there are errors in device's spec
// if fully matches in current and next config, returns false, false
// if fully matched next but not current, returns false, true
// if not fully matched next boot, returns true, true
func (h configurationManager) ValidateDeviceNvSpec(ctx context.Context, device *v1alpha1.NicDevice) (bool, bool, []string, error) {
	logger := log.FromContext(ctx)
	logger.Info("configurationManager.ValidateDeviceNvSpec", "device", device.Name)

	// 1. Query current nv config for every port.
	nvConfigsForPorts, err := h.queryNvConfigs(ctx, device)
	if err != nil {
		logger.Error(err, "failed to query nv configs", "device", device.Name)
		return false, false, nil, err
	}
	firstPort := device.Status.Ports[0]
	firstPortConfig := nvConfigsForPorts[firstPort.PCI]

	// 2. Reset-to-default takes precedence over everything else.
	if device.Spec.Configuration.ResetToDefault {
		resetNeeded := false
		rebootNeeded := false
		for _, nvConfig := range nvConfigsForPorts {
			resetNeededForPort, rebootNeededForPort, err := h.configValidation.ValidateResetToDefault(nvConfig)
			if err != nil {
				logger.Error(err, "failed to validate reset to default", "device", device.Name)
				return false, false, nil, err
			}
			resetNeeded = resetNeeded || resetNeededForPort
			rebootNeeded = rebootNeeded || rebootNeededForPort
		}
		return resetNeeded, rebootNeeded, nil, nil
	}

	// 3. Build native desired configuration, excluding profile defaults owned by doSPCX.
	//    Validated against the device's next boot, exactly like the apply path — so a value already staged
	//    for next boot but not yet rebooted reports reboot-required instead of looping.
	desiredParams, err := h.constructDesiredNvParams(ctx, device, firstPortConfig, false)
	if err != nil {
		logger.Error(err, "failed to calculate desired nvconfig parameters", "device", device.Name)
		return false, false, nil, err
	}
	logger.V(2).Info("validating native NVConfig parameters", "device", device.Name, "params", desiredParams)

	configUpdateNeeded, rebootNeeded, unsupportedParams := validateTemplateParamsApplied(
		logger.WithValues("device", device.Name), nvConfigsForPorts, desiredParams)
	logger.V(2).Info("native NVConfig validation complete",
		"device", device.Name,
		"configUpdateNeeded", configUpdateNeeded,
		"rebootNeeded", rebootNeeded,
		"unsupportedParams", unsupportedParams)
	if configUpdateNeeded {
		logger.Info("native NVConfig is not yet applied to next boot", "device", device.Name)
	}
	if len(unsupportedParams) > 0 {
		logger.Info("some native NVConfig parameters are unsupported on this device and will be skipped", "device", device.Name, "params", unsupportedParams)
	}

	// 4. Validate the prepared doSPCX NVConfig plan separately. Breakout is a
	// reboot barrier: post-breakout is considered only after breakout matches
	// both the current and pending device state.
	plan, err := h.preparedSpectrumXPlan(device)
	if err != nil {
		return false, false, unsupportedParams, err
	}
	if plan != nil {
		phase, planUpdateNeeded, planRebootNeeded, err := h.spectrumXNVConfigPhase(ctx, device, plan, desiredParams, nvConfigsForPorts)
		if err != nil {
			return false, false, unsupportedParams, err
		}
		configUpdateNeeded = configUpdateNeeded || planUpdateNeeded
		rebootNeeded = rebootNeeded || planRebootNeeded
		logger.V(2).Info("doSPCX NVConfig phase validation complete",
			"device", device.Name,
			"phase", phase,
			"configUpdateNeeded", planUpdateNeeded,
			"rebootNeeded", planRebootNeeded)
	}

	logger.V(2).Info("nv spec validation result", "device", device.Name,
		"configUpdateNeeded", configUpdateNeeded, "rebootNeeded", rebootNeeded, "unsupportedParams", unsupportedParams)
	return configUpdateNeeded, rebootNeeded, unsupportedParams, nil
}

// validateTemplateParamsApplied checks the desired template + rawNvConfig params against every port.
// returns bool - nv config update required (a param's desired value is missing from next boot)
// returns bool - reboot required
// returns []string - desired params hidden on the device (absent from NextBootConfig); sorted, deduped
func validateTemplateParamsApplied(logger logr.Logger, nvConfigsForPorts map[string]types.NvConfigQuery, desiredConfig map[string]string) (bool, bool, []string) {
	configUpdateNeeded := false
	rebootNeeded := false
	unsupportedSet := map[string]struct{}{}

	for pciAddr, nvConfig := range nvConfigsForPorts {
		for parameter, desiredValue := range desiredConfig {
			nextValues, foundInNextBoot := nvConfig.NextBootConfig[parameter]
			if !foundInNextBoot {
				// Param unsupported on this device (e.g. hidden because ADVANCED_PCI_SETTINGS is off,
				// or the variant simply doesn't expose it). Apply skips the same param and reports
				// ApplyStatusPartiallyApplied; record it here so the controller can surface
				// PartiallyApplied even when nothing else needs to change.
				unsupportedSet[parameter] = struct{}{}
				continue
			}
			currentValues, foundInCurrent := nvConfig.CurrentConfig[parameter]
			nextMatches := nvconfig.ValueMatches(nextValues, desiredValue)
			currentMatches := foundInCurrent && nvconfig.ValueMatches(currentValues, desiredValue)
			if nextMatches && currentMatches {
				continue
			}
			logger.Info("NVConfig parameter differs from desired value",
				"pciAddr", pciAddr, "parameter", parameter, "desiredValue", desiredValue,
				"currentValues", currentValues, "nextBootValues", nextValues,
				"currentMatches", currentMatches, "nextBootMatches", nextMatches)
			configUpdateNeeded = configUpdateNeeded || !nextMatches
			rebootNeeded = true
		}
	}

	var unsupportedParams []string
	if len(unsupportedSet) > 0 {
		unsupportedParams = make([]string, 0, len(unsupportedSet))
		for name := range unsupportedSet {
			unsupportedParams = append(unsupportedParams, name)
		}
		sort.Strings(unsupportedParams)
	}

	return configUpdateNeeded, rebootNeeded, unsupportedParams
}

type nvConfigApplyDiff struct {
	changed     map[string]string
	unchanged   []string
	unsupported []string
}

func buildNVConfigApplyDiff(nvConfig types.NvConfigQuery, desiredConfig map[string]string, withDefault, force bool) nvConfigApplyDiff {
	diff := nvConfigApplyDiff{
		changed:     make(map[string]string, len(desiredConfig)),
		unchanged:   []string{},
		unsupported: []string{},
	}
	for param, value := range desiredConfig {
		if force {
			diff.changed[param] = value
			continue
		}
		nextValues, found := nvConfig.NextBootConfig[param]
		if !found {
			diff.unsupported = append(diff.unsupported, param)
			continue
		}
		if !withDefault && nvconfig.ValueMatches(nextValues, value) {
			diff.unchanged = append(diff.unchanged, param)
			continue
		}
		diff.changed[param] = value
	}
	sort.Strings(diff.unchanged)
	sort.Strings(diff.unsupported)
	return diff
}

func (h configurationManager) applySpectrumXNVConfig(
	ctx context.Context,
	device *v1alpha1.NicDevice,
	plan *spectrumx.Plan,
	utils spectrumXNVConfigUtils,
	nvConfigsForPorts map[string]types.NvConfigQuery,
	desiredParams map[string]string,
	options *types.ConfigurationOptions,
) (*types.ConfigurationApplyResult, error) {
	phase := spectrumXNVConfigPhaseBreakout
	updateNeeded := false
	rebootNeeded := false
	typedOperations := make([]dmscli.XPathOperation, 0, len(plan.Breakout)+len(plan.PostBreakout))
	if options.Force {
		typedOperations = append(typedOperations, plan.Breakout...)
		typedOperations = append(typedOperations, plan.PostBreakout...)
		// Force bypasses drift decisions, but cannot bypass ownership checks.
		if len(desiredParams) > 0 {
			if _, _, err := validateSpectrumXNVConfig(ctx, utils, device.Status.Ports, typedOperations, desiredParams, nvConfigsForPorts); err != nil {
				return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
			}
		}
	} else {
		var err error
		phase, updateNeeded, rebootNeeded, err = h.spectrumXNVConfigPhase(ctx, device, plan, desiredParams, nvConfigsForPorts)
		if err != nil {
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		if options.WithDefault && phase == spectrumXNVConfigPhasePostBreakout {
			typedOperations = append(typedOperations, plan.Breakout...)
			typedOperations = append(typedOperations, plan.PostBreakout...)
		} else if updateNeeded || options.WithDefault {
			if phase == spectrumXNVConfigPhaseBreakout {
				typedOperations = append(typedOperations, plan.Breakout...)
			} else {
				typedOperations = append(typedOperations, plan.PostBreakout...)
			}
		}
	}

	// Each discovered PCI function exposes local DMS port 1, just as in
	// validation. Preserve native override precedence within each target's batch.
	status := types.ApplyStatusNothingToDo
	applied := false
	for _, port := range device.Status.Ports {
		config := nvConfigsForPorts[port.PCI]
		diff := buildNVConfigApplyDiff(config, desiredParams,
			options.WithDefault || len(typedOperations) > 0, options.Force)
		if len(diff.unsupported) > 0 {
			status = types.ApplyStatusPartiallyApplied
		}
		log.FromContext(ctx).V(2).Info("combined doSPCX NVConfig apply diff",
			"device", device.Name, "pciAddr", port.PCI, "phase", phase,
			"withDefault", options.WithDefault, "force", options.Force,
			"nativeApplyCount", len(diff.changed), "typedOperationCount", len(typedOperations),
			"unsupportedParams", diff.unsupported)
		if len(diff.changed) == 0 && len(typedOperations) == 0 {
			continue
		}
		applyStatus, err := utils.SetNvConfigParametersBatchWithXPaths(
			ctx, port, 1, diff.changed, typedOperations, options.WithDefault, options.Force)
		if err != nil {
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf(
				"apply combined doSPCX %s NVConfig for device %q on PCI function %q: %w",
				phase, device.Name, port.PCI, err)
		}
		if applyStatus == types.ApplyStatusNothingToDo {
			if len(device.Status.Ports) > 1 && len(desiredParams) > 0 {
				// Earlier writes may have staged parameters shared by functions.
				config, err = h.nvConfigUtils.QueryNvConfig(ctx, port, nil)
				if err != nil {
					return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf(
						"refresh NVConfig after no-op on PCI function %q: %w", port.PCI, err)
				}
			}
			nativeUpdateNeeded, _, _ := validateTemplateParamsApplied(
				log.FromContext(ctx).WithValues("device", device.Name),
				map[string]types.NvConfigQuery{port.PCI: config}, desiredParams)
			targetUpdateNeeded := updateNeeded
			if targetUpdateNeeded && !nativeUpdateNeeded && len(device.Status.Ports) > 1 {
				// Another function may be the only source of the global typed drift.
				// Do not stop before reaching it when this function needs no write.
				targetUpdateNeeded, _, err = validateSpectrumXNVConfig(ctx, utils,
					[]v1alpha1.NicDevicePortSpec{port}, typedOperations, desiredParams,
					map[string]types.NvConfigQuery{port.PCI: config})
				if err != nil {
					return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
				}
			}
			if !targetUpdateNeeded && !nativeUpdateNeeded {
				continue
			}
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf(
				"apply combined doSPCX %s NVConfig for device %q on PCI function %q did not stage the mismatched configuration",
				phase, device.Name, port.PCI)
		}
		if applyStatus != types.ApplyStatusSuccess {
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf(
				"apply combined doSPCX %s NVConfig for device %q on PCI function %q returned status %d",
				phase, device.Name, port.PCI, applyStatus)
		}
		applied = true
	}
	if !applied {
		return &types.ConfigurationApplyResult{Status: status, RebootRequired: rebootNeeded}, nil
	}
	if err := h.verifySpectrumXNVConfigStaged(
		ctx, device, utils, desiredParams, typedOperations); err != nil {
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf(
			"verify combined doSPCX %s NVConfig for device %q: %w",
			phase, device.Name, err)
	}
	if status != types.ApplyStatusPartiallyApplied {
		status = types.ApplyStatusSuccess
	}
	return &types.ConfigurationApplyResult{Status: status, RebootRequired: true}, nil
}

// ApplyNVConfiguration calculates device's missing nv spec configuration and applies it to the device on the host
// returns *ConfigurationApplyResult - result of the apply operation
// returns error - there were errors while applying nv configuration
func (h configurationManager) ApplyNVConfiguration(ctx context.Context, device *v1alpha1.NicDevice, options *types.ConfigurationOptions) (*types.ConfigurationApplyResult, error) {
	logger := log.FromContext(ctx)
	logger.Info("configurationManager.ApplyNVConfiguration", "device", device.Name)

	if device.Spec.Configuration == nil {
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusNothingToDo}, nil
	}
	if options == nil {
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, fmt.Errorf("configuration options must not be nil")
	}
	var plan *spectrumx.Plan
	var spectrumXUtils spectrumXNVConfigUtils
	if !device.Spec.Configuration.ResetToDefault {
		var err error
		plan, spectrumXUtils, err = h.preparedSpectrumXNVConfig(device)
		if err != nil {
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
	}

	// 1. Query current nv config for every port.
	nvConfigsForPorts, err := h.queryNvConfigs(ctx, device)
	if err != nil {
		logger.Error(err, "failed to query nv configs", "device", device.Name)
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
	}
	firstPort := device.Status.Ports[0]
	firstPortConfig := nvConfigsForPorts[firstPort.PCI]

	// 2. Reset-to-default takes precedence: reset and finish.
	if device.Spec.Configuration.ResetToDefault {
		return h.applyResetToDefault(device, firstPort, firstPortConfig)
	}

	// 3. Build the complete native desired configuration. The Network Bay profile, when present,
	// is folded into the same map and sent through the regular DMS raw-parameter path.
	desiredParams, err := h.constructDesiredNvParams(ctx, device, firstPortConfig, options.Force)
	if err != nil {
		logger.Error(err, "failed to calculate desired nvconfig parameters", "device", device.Name)
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
	}
	logger.V(2).Info("native NVConfig desired parameters built", "device", device.Name, "params", desiredParams, "force", options.Force)

	// Spectrum-X combines template-derived native and typed NVConfig into one
	// DMS action per PCI function.
	if plan != nil {
		result, err := h.applySpectrumXNVConfig(
			ctx, device, plan, spectrumXUtils, nvConfigsForPorts, desiredParams, options)
		if err != nil {
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		return result, nil
	}

	// Non-Spectrum-X devices keep the existing per-PF raw apply behavior.
	anyParamsApplied := false
	hasUnsupportedParams := false
	for _, port := range device.Status.Ports {
		nvConfig := nvConfigsForPorts[port.PCI]
		diff := buildNVConfigApplyDiff(nvConfig, desiredParams, options.WithDefault, options.Force)
		batch := diff.changed
		hasUnsupportedParams = hasUnsupportedParams || len(diff.unsupported) > 0
		target := "pci/" + port.PCI
		logger.V(2).Info("nv config apply diff",
			"device", device.Name,
			"target", target,
			"withDefault", options.WithDefault,
			"force", options.Force,
			"comparedToNextBoot", !options.WithDefault && !options.Force,
			"desiredCount", len(desiredParams),
			"changedCount", len(batch),
			"changedParams", batch,
			"unchangedCount", len(diff.unchanged),
			"unchangedParams", diff.unchanged,
			"unsupportedCount", len(diff.unsupported),
			"unsupportedParams", diff.unsupported)
		if len(batch) == 0 {
			continue
		}
		logger.V(2).Info("applying nv config batch", "device", device.Name, "target", target, "params", batch, "force", options.Force)
		applyStatus, err := h.setNvConfigParametersBatch(ctx, port, batch, options.WithDefault, options.Force)
		if err != nil {
			logger.Error(err, "Failed to apply nv config parameters", "device", device.Name, "params", batch)
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		if applyStatus == types.ApplyStatusSuccess {
			anyParamsApplied = true
		}
	}

	if !anyParamsApplied && !hasUnsupportedParams {
		logger.V(2).Info("nv config already up to date, nothing to apply", "device", device.Name)
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusNothingToDo}, nil
	}

	status := types.ApplyStatusSuccess
	if hasUnsupportedParams {
		status = types.ApplyStatusPartiallyApplied
	}
	rebootRequired := anyParamsApplied
	logger.Info("nv config applied", "device", device.Name, "status", status, "rebootRequired", rebootRequired)

	return &types.ConfigurationApplyResult{Status: status, RebootRequired: rebootRequired}, nil
}

func extrapolatePortParamsFromNumOfPF(params map[string]string) {
	extrapolatePortParams(params, params[consts.NumOfPfParam])
}

func extrapolatePortParams(params map[string]string, numPFs string) {
	portCount, err := strconv.Atoi(numPFs)
	if err != nil || portCount < 2 {
		return
	}

	baseValues := map[string]string{}
	for param, value := range params {
		portNum, ok := consts.PortSuffixNum(param)
		if !ok || portNum != 1 {
			continue
		}
		base := param[:len(param)-len(strconv.Itoa(portNum))-2]
		baseValues[base] = value
	}
	for base, baseValue := range baseValues {
		for portNum := 1; portNum <= portCount; portNum++ {
			param := consts.PortParam(base, portNum)
			if _, exists := params[param]; !exists {
				params[param] = baseValue
			}
		}
	}
}

func (h configurationManager) setNvConfigParametersBatch(
	ctx context.Context,
	port v1alpha1.NicDevicePortSpec,
	params map[string]string,
	withDefault bool,
	force bool,
) (types.ApplyStatus, error) {
	if contextual, ok := h.nvConfigUtils.(contextualNVConfigBatchSetter); ok {
		return contextual.SetNvConfigParametersBatchWithContext(ctx, port, params, withDefault, force)
	}
	return h.nvConfigUtils.SetNvConfigParametersBatch(port, params, withDefault, force)
}

// applyResetToDefault resets NV config to defaults, preserving BF3 operation mode
func (h configurationManager) applyResetToDefault(device *v1alpha1.NicDevice, port v1alpha1.NicDevicePortSpec, portConfig types.NvConfigQuery) (*types.ConfigurationApplyResult, error) {
	log.Log.Info("resetting nv config to default", "device", device.Name)
	bf3OperationModeValue, isBF3device := portConfig.CurrentConfig[consts.BF3OperationModeParam]

	err := h.nvConfigUtils.ResetNvConfig(port)
	if err != nil {
		log.Log.Error(err, "Failed to reset nv config", "device", device.Name)
		return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
	}

	// We need to restore the previous mode of operation for the BlueField devices, otherwise they might become unavailable if the mode changes
	if isBF3device {
		val := bf3OperationModeValue[0]
		mode := ""
		switch val {
		case consts.NvParamBF3DpuMode:
			mode = "DPU"
		case consts.NvParamBF3NicMode:
			mode = "NIC"
		}
		log.Log.Info(fmt.Sprintf("The device %s is the BlueField-3, restoring the previous mode of operation (%s mode) after configuration reset", device.Name, mode))
		err = h.nvConfigUtils.SetNvConfigParameter(port, consts.BF3OperationModeParam, val)
		if err != nil {
			log.Log.Error(err, "Failed to restore the BlueField device mode of operation", "device", device.Name, "mode", mode, "param", consts.BF3OperationModeParam, "value", val)
			return &types.ConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
	}

	return &types.ConfigurationApplyResult{Status: types.ApplyStatusSuccess, RebootRequired: true}, nil
}

// ApplyRuntimeConfiguration calculates device's missing runtime spec configuration and applies it to the device on the host
// returns *RuntimeConfigurationApplyResult - result of the apply operation
// returns error - there were errors while applying runtime configuration
func (h configurationManager) ApplyRuntimeConfiguration(ctx context.Context, device *v1alpha1.NicDevice) (*types.RuntimeConfigurationApplyResult, error) {
	logger := log.FromContext(ctx)
	logger.Info("configurationManager.ApplyRuntimeConfiguration", "device", device.Name)

	if device.Spec.Configuration == nil || device.Spec.Configuration.Template == nil {
		return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusNothingToDo}, nil
	}
	plan, err := h.preparedSpectrumXPlan(device)
	if err != nil {
		return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
	}

	if plan != nil && plan.ConfigureError != nil {
		return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed},
			fmt.Errorf("doSPCX configure plan is not ready: %w", plan.ConfigureError)
	}

	genericApplied, err := h.configValidation.RuntimeConfigApplied(device)
	if err != nil {
		logger.Error(err, "failed to validate generic runtime configuration", "device", device.Name)
		return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
	}

	// firstUnappliedGroup is the index of the first doSPCX runtime group that has to be applied.
	// Only the plan's tail starting at that group is replayed, so an already applied disruptive
	// group (link-runtime toggles the link admin state) is not replayed just because a later group,
	// such as a CC process that is no longer tracked after a daemon restart, needs work.
	spectrumXApplied := true
	firstUnappliedGroup := 0
	if plan != nil {
		firstUnappliedGroup, err = h.spectrumXRuntimeFirstUnappliedGroup(ctx, device, plan, false)
		if err != nil {
			logger.Error(err, "failed to validate doSPCX runtime configuration", "device", device.Name)
			return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		spectrumXApplied = firstUnappliedGroup == len(plan.RuntimeConfig)
	}

	if genericApplied && spectrumXApplied {
		logger.V(2).Info("runtime configuration is already applied", "device", device.Name)
		return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusNothingToDo}, nil
	}

	if !genericApplied {
		logger.Info("applying generic runtime configuration", "device", device.Name)
		if err := h.applyGenericRuntimeConfiguration(device); err != nil {
			return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		// Generic settings may overlap doSPCX paths. Reapply the whole authored plan afterward even
		// when it matched before generic configuration was changed.
		if plan != nil {
			spectrumXApplied = false
			firstUnappliedGroup = 0
		}
	}

	// The doSPCX plan is applied last so its authored operation ordering and final values win over
	// any overlapping generic runtime settings.
	if !spectrumXApplied {
		logger.Info("applying doSPCX runtime configuration", "device", device.Name,
			"groups", len(plan.RuntimeConfig)-firstUnappliedGroup, "totalGroups", len(plan.RuntimeConfig),
			"fromGroupIndex", firstUnappliedGroup)
		if err := h.applySpectrumXRuntimeGroups(ctx, device, plan, firstUnappliedGroup); err != nil {
			return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed}, err
		}
		spectrumXApplied, err = h.validateSpectrumXRuntimeConfig(ctx, device, plan)
		if err != nil {
			return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed},
				fmt.Errorf("validate applied doSPCX runtime configuration for device %q: %w", device.Name, err)
		}
		if !spectrumXApplied {
			return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusFailed},
				fmt.Errorf("doSPCX runtime configuration did not converge for device %q", device.Name)
		}
	}

	return &types.RuntimeConfigurationApplyResult{Status: types.ApplyStatusSuccess}, nil
}

func (h configurationManager) applyGenericRuntimeConfiguration(device *v1alpha1.NicDevice) error {
	desired := h.configValidation.CalculateDesiredRuntimeConfig(device)
	ports := device.Status.Ports

	if desired.MaxReadRequestSize != 0 {
		for _, port := range ports {
			if err := h.configurationUtils.SetMaxReadRequestSize(port.PCI, desired.MaxReadRequestSize); err != nil {
				log.Log.Error(err, "failed to apply maxReadRequestSize", "device", device)
				return err
			}
		}
	}

	// Apply QoS settings (trust, PFC, ToS) via DMS
	if desired.Qos != nil && (desired.Qos.Trust != "" || desired.Qos.PFC != "" || desired.Qos.ToS != 0) {
		if err := h.configurationUtils.SetQoSSettings(device, desired.Qos); err != nil {
			log.Log.Error(err, "failed to apply QoS settings", "device", device)
			return err
		}
	}

	// Apply per-port runtime settings
	for _, port := range ports {
		if port.NetworkInterface == "" {
			log.Log.V(2).Info("skipping runtime config apply for port with empty NetworkInterface", "device", device.Name, "port", port.PCI)
			continue
		}
		if err := h.applyPortRuntimeConfig(port.NetworkInterface, device, desired); err != nil {
			return err
		}
	}
	return nil
}

// applyPortRuntimeConfig applies per-port runtime settings (RoCE mode, QoS extended, runtime perf)
func (h configurationManager) applyPortRuntimeConfig(iface string, device *v1alpha1.NicDevice, desired types.DesiredRuntimeConfig) error {
	if desired.RoceMode != 0 {
		if err := h.configurationUtils.SetRoceMode(iface, desired.RoceMode); err != nil {
			log.Log.Error(err, "failed to apply roceMode", "device", device, "interface", iface)
			return err
		}
	}

	if desired.Qos != nil {
		if err := h.applyPortExtendedQoS(iface, device, desired.Qos); err != nil {
			return err
		}
	}

	if desired.RuntimePerf != nil && desired.RuntimePerf.Enabled {
		if err := h.applyPortRuntimePerf(iface, device, desired.RuntimePerf); err != nil {
			return err
		}
	}

	return nil
}

// applyPortExtendedQoS applies per-port extended QoS settings (CableLen, ECN, PauseFrames)
func (h configurationManager) applyPortExtendedQoS(iface string, device *v1alpha1.NicDevice, qos *v1alpha1.QosSpec) error {
	if qos.CableLen != 0 {
		if err := h.configurationUtils.SetCableLen(iface, qos.CableLen); err != nil {
			log.Log.Error(err, "failed to apply cableLen", "device", device, "interface", iface)
			return err
		}
	}

	if qos.ECN != nil {
		if err := h.configurationUtils.SetECNEnabled(iface, qos.ECN.Priority, qos.ECN.Enabled, qos.ECN.Enabled); err != nil {
			log.Log.Error(err, "failed to apply ECN", "device", device, "interface", iface)
			return err
		}
	}

	if qos.PauseFrames != nil {
		if err := h.configurationUtils.SetPauseFrames(iface, qos.PauseFrames.Enabled); err != nil {
			log.Log.Error(err, "failed to apply pauseFrames", "device", device, "interface", iface)
			return err
		}
	}

	return nil
}

// applyPortRuntimePerf applies per-port runtime performance settings (ring size, channels, LRO)
func (h configurationManager) applyPortRuntimePerf(iface string, device *v1alpha1.NicDevice, perf *v1alpha1.RuntimePerformanceOptimizedSpec) error {
	if perf.RxRingSize != 0 || perf.TxRingSize != 0 {
		if err := h.configurationUtils.SetRingSize(iface, perf.RxRingSize, perf.TxRingSize); err != nil {
			log.Log.Error(err, "failed to apply ringSize", "device", device, "interface", iface)
			return err
		}
	}

	if perf.CombinedChannels != 0 {
		// Check if the driver exposes combined channels before attempting to set
		current, err := h.configurationUtils.GetCombinedChannels(iface)
		if err != nil {
			log.Log.Error(err, "failed to get combinedChannels", "device", device, "interface", iface)
			return err
		}
		if current != 0 {
			if err = h.configurationUtils.SetCombinedChannels(iface, perf.CombinedChannels); err != nil {
				log.Log.Error(err, "failed to apply combinedChannels", "device", device, "interface", iface)
				return err
			}
		} else {
			log.Log.V(2).Info("skipping combinedChannels apply, driver does not expose combined channels", "device", device, "interface", iface)
		}
	}

	if perf.LRO != nil {
		if err := h.configurationUtils.SetLRO(iface, *perf.LRO); err != nil {
			log.Log.Error(err, "failed to apply LRO", "device", device, "interface", iface)
			return err
		}
	}

	return nil
}

// ResetNicFirmware resets NIC's firmware
// Operation can be long, required context to be able to terminate by timeout
// IB devices need to communicate with other nodes for confirmation
// return err - there were errors while resetting NIC firmware
func (h configurationManager) ResetNicFirmware(ctx context.Context, device *v1alpha1.NicDevice) error {
	log.Log.Info("configurationManager.ResetNicFirmware", "device", device.Name)
	err := h.configurationUtils.ResetNicFirmware(ctx, device.Status.Ports[0].PCI)
	if err != nil {
		log.Log.Error(err, "Failed to reset NIC firmware", "device", device.Name)
		return err
	}

	return nil
}

// spectrumXEnabled reports whether the device's template requests Spectrum-X optimization.
func spectrumXEnabled(device *v1alpha1.NicDevice) bool {
	return device.Spec.Configuration != nil &&
		device.Spec.Configuration.Template != nil &&
		device.Spec.Configuration.Template.SpectrumXOptimized != nil &&
		device.Spec.Configuration.Template.SpectrumXOptimized.Enabled
}

// hasNetworkBaySpec reports whether the device has a Network Bay template configured AND was
// detected as part of a Network Bay card. Both are required to resolve its system configuration
// profile. ResetToDefault takes precedence over profile management.
func hasNetworkBaySpec(device *v1alpha1.NicDevice) bool {
	return device.Spec.Configuration != nil &&
		!device.Spec.Configuration.ResetToDefault &&
		device.Spec.Configuration.Template != nil &&
		device.Spec.Configuration.Template.NetworkBay != nil &&
		device.Status.NetworkBay != nil &&
		len(device.Status.Ports) > 0
}

// constructDesiredNvParams merges the named Network Bay system profile below the existing desired
// parameter layers. All returned keys are concrete mlxconfig parameters, including expanded array
// ranges from the system profile.
func (h configurationManager) constructDesiredNvParams(
	ctx context.Context, device *v1alpha1.NicDevice, query types.NvConfigQuery, force bool) (map[string]string, error) {
	desiredParams := map[string]string{}

	profileParams, err := h.getSystemConfParams(ctx, device)
	if err != nil {
		return nil, err
	}
	overrides, err := h.configValidation.ConstructNvParamMapFromTemplate(device, query)
	if err != nil {
		return nil, err
	}
	combinedProfile := len(profileParams) > 0 && spectrumXEnabled(device)
	if combinedProfile && force {
		// Expand each layer before filtering so Force cannot recreate a shadowed
		// profile default. Explicit overrides retain their higher priority.
		numPFs := profileParams[consts.NumOfPfParam]
		if value, exists := overrides[consts.NumOfPfParam]; exists {
			numPFs = value
		}
		expandedOverrides := maps.Clone(overrides)
		extrapolatePortParams(expandedOverrides, numPFs)
		// An inferred sibling value must not replace an explicit profile value.
		// Only a caller-provided override may do that, just as in ordinary apply.
		for param := range profileParams {
			if _, explicit := overrides[param]; !explicit {
				delete(expandedOverrides, param)
			}
		}
		overrides = expandedOverrides
		profileParams = maps.Clone(profileParams)
		extrapolatePortParams(profileParams, numPFs)
	}
	if combinedProfile {
		plan, err := h.preparedSpectrumXPlan(device)
		if err != nil {
			return nil, err
		}
		if plan == nil {
			return nil, fmt.Errorf("matching doSPCX plan is required to filter Network Bay profile")
		}
		operations := append(append([]dmscli.XPathOperation{}, plan.Breakout...), plan.PostBreakout...)
		profileParams, err = nvconfig.FilterProfileParams(ctx, h.execInterface, device.Status.Ports, operations, profileParams)
		if err != nil {
			return nil, fmt.Errorf("filter Network Bay profile: %w", err)
		}
	}
	mergeParams(desiredParams, profileParams)
	mergeParams(desiredParams, overrides)
	if force && !combinedProfile {
		extrapolatePortParamsFromNumOfPF(desiredParams)
	}

	return desiredParams, nil
}

func (h configurationManager) getSystemConfParams(ctx context.Context, device *v1alpha1.NicDevice) (map[string]string, error) {
	if !hasNetworkBaySpec(device) {
		return nil, nil
	}
	if h.systemConfParams == nil {
		return nil, fmt.Errorf("nvconfig utility does not support system configuration profile resolution")
	}

	conf := device.Spec.Configuration.Template.NetworkBay.Conf
	asic := device.Status.NetworkBay.Asic
	port := device.Status.Ports[0]

	params, err := h.systemConfParams.GetSystemConfParams(ctx, port, conf, asic)
	if err != nil {
		log.Log.Error(err, "failed to resolve system configuration profile", "device", device.Name, "conf", conf, "asic", asic)
		return nil, err
	}
	return params, nil
}

func (h configurationManager) queryNvConfigs(ctx context.Context, device *v1alpha1.NicDevice) (map[string]types.NvConfigQuery, error) {
	nvConfigs := make(map[string]types.NvConfigQuery)
	for _, port := range device.Status.Ports {
		nvConfig, err := h.nvConfigUtils.QueryNvConfig(ctx, port, nil)
		if err != nil {
			return nil, err
		}
		nvConfigs[port.PCI] = nvConfig
	}
	return nvConfigs, nil
}

// getRawNvConfigParams extracts rawNvConfig params from the device template,
// dropping _Pn params whose port index is beyond the device's port count.
func getRawNvConfigParams(device *v1alpha1.NicDevice) map[string]string {
	template := device.Spec.Configuration.Template
	if template == nil || len(template.RawNvConfig) == 0 {
		return nil
	}
	portCount := len(device.Status.Ports)
	params := make(map[string]string, len(template.RawNvConfig))
	for _, rawParam := range template.RawNvConfig {
		if n, ok := consts.PortSuffixNum(rawParam.Name); ok && n > portCount {
			continue
		}
		params[rawParam.Name] = rawParam.Value
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

func NewConfigurationManager(eventRecorder record.EventRecorder, dmsManager dms.DMSManager, nvConfigUtils nvconfig.NVConfigUtils, spectrumXConfigManager spectrumx.SpectrumXManager) ConfigurationManager {
	utils := newConfigurationUtils(dmsManager)
	systemConfParams, _ := nvConfigUtils.(nvconfig.SystemConfParamsProvider)
	return configurationManager{
		configurationUtils:     utils,
		configValidation:       newConfigValidation(utils),
		nvConfigUtils:          nvConfigUtils,
		systemConfParams:       systemConfParams,
		spectrumXConfigManager: spectrumXConfigManager,
		execInterface:          execUtils.New(),
	}
}
