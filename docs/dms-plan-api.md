<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# Shared DMS plan API

The shared `DMSPlanParams` kind is namespaced (`dms.nvidia.com/v1alpha1`).
Its `blueprintRef` names a same-namespace ConfigMap containing structured YAML
in `data["blueprint.yaml"]`. The Spectrum-X Operator installs the CRD and
publishes the resolved host bindings. The shared schema source is the
`github.com/Mellanox/dms-lib/api` module pinned in [go.mod](../go.mod).
Set blueprint parameters as strings in `spec.parameters`. An optional
`spec.targetMap` supplies the topology for the producer to resolve.

NCO references a plan by name with `spec.planRef: spectrum-x-plan` on
NicConfigurationTemplate. The template, NicDevice and DMSPlanParams must share
a namespace. NicDevice carries the name in `spec.configuration.planRef`.
`SpectrumXRailPoolConfig.spec.dmsPlanParamsRef` is required. Set it to
`""` for OVS or supply a plan name in the pool's namespace once the
Spectrum-X plan integration is enabled.

Plan references are enabled by the DMS library integration. NCO accepts a
plan-only template or ordinary template settings as explicit overrides, and
rejects combining a plan reference with resetToDefault. The obsolete
`template.spectrumXOptimized` section is removed. Spectrum-X Operator obtains
xplane service configuration from the selected plan while preserving its
existing rail-networking inputs and readiness gates.
