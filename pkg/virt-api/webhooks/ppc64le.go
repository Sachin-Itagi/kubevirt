/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package webhooks

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfield "k8s.io/apimachinery/pkg/util/validation/field"

	v1 "kubevirt.io/api/core/v1"
)

// ppc64leVideoType is the only video model supported on ppc64le.
const ppc64leVideoType = "virtio"

// ppc64leValidator checks one ppc64le-specific constraint of a VMI spec and
// returns a cause for every violation it finds (nil when the spec is valid).
type ppc64leValidator func(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause

// ppc64leValidators lists every check run by
// ValidateVirtualMachineInstancePPC64LESetting. To add a new ppc64le
// constraint, write a ppc64leValidator and append it here.
var ppc64leValidators = []ppc64leValidator{
	validateWatchdogPPC64LE,
	validateVideoTypePPC64LE,
	validateACPIPPC64LE,
	validateSMMPPC64LE,
	validateEFIPPC64LE,
}

// ValidateVirtualMachineInstancePPC64LESetting is used by the validating
// webhook to reject VMI specs that use features unsupported on ppc64le.
// field is the path of the spec in the validated object; it is used to build
// the Field of each returned cause. The caller is responsible for invoking it
// only for ppc64le VMIs.
func ValidateVirtualMachineInstancePPC64LESetting(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	// Never panic inside an admission webhook.
	if spec == nil {
		return nil
	}

	var statusCauses []metav1.StatusCause
	for _, validate := range ppc64leValidators {
		statusCauses = append(statusCauses, validate(field, spec)...)
	}
	return statusCauses
}

// unsupportedPPC64LE builds a "field value not supported" cause for the field
// found at path (relative to field).
func unsupportedPPC64LE(field *k8sfield.Path, message string, path ...string) metav1.StatusCause {
	return metav1.StatusCause{
		Type:    metav1.CauseTypeFieldValueNotSupported,
		Message: message,
		Field:   field.Child(path[0], path[1:]...).String(),
	}
}

// validateACPIPPC64LE rejects an explicitly enabled ACPI feature.
// An unset ACPI.Enabled is not rejected.
func validateACPIPPC64LE(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	features := spec.Domain.Features
	if features == nil || features.ACPI.Enabled == nil || !*features.ACPI.Enabled {
		return nil
	}

	return []metav1.StatusCause{
		unsupportedPPC64LE(field, "ACPI is not supported on ppc64le architecture",
			"domain", "features", "acpi", "enabled"),
	}
}

// validateSMMPPC64LE rejects the SMM feature unless it is explicitly disabled.
// Unlike ACPI, an SMM block with an unset Enabled is treated as enabled.
func validateSMMPPC64LE(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	features := spec.Domain.Features
	if features == nil || features.SMM == nil || (features.SMM.Enabled != nil && !*features.SMM.Enabled) {
		return nil
	}

	return []metav1.StatusCause{
		unsupportedPPC64LE(field, "SMM is not supported on ppc64le architecture",
			"domain", "features", "smm"),
	}
}

// validateEFIPPC64LE rejects any EFI bootloader configuration.
func validateEFIPPC64LE(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	firmware := spec.Domain.Firmware
	if firmware == nil || firmware.Bootloader == nil || firmware.Bootloader.EFI == nil {
		return nil
	}

	return []metav1.StatusCause{
		unsupportedPPC64LE(field, "EFI boot is not supported on ppc64le architecture",
			"domain", "firmware", "bootloader", "efi"),
	}
}

// validateWatchdogPPC64LE rejects any watchdog device other than I6300ESB.
func validateWatchdogPPC64LE(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	watchdog := spec.Domain.Devices.Watchdog
	if watchdog == nil || isOnlyI6300ESBWatchdog(watchdog) {
		return nil
	}

	return []metav1.StatusCause{
		unsupportedPPC64LE(field, "ppc64le only supports I6300ESB watchdog device",
			"domain", "devices", "watchdog"),
	}
}

// validateVideoTypePPC64LE rejects any video model other than ppc64leVideoType.
func validateVideoTypePPC64LE(field *k8sfield.Path, spec *v1.VirtualMachineInstanceSpec) []metav1.StatusCause {
	video := spec.Domain.Devices.Video
	if video == nil || video.Type == ppc64leVideoType {
		return nil
	}

	return []metav1.StatusCause{
		unsupportedPPC64LE(field,
			fmt.Sprintf("video model '%s' is not supported on ppc64le architecture", video.Type),
			"domain", "devices", "video", "type"),
	}
}
