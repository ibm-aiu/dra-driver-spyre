/*
 * Copyright 2023 The Kubernetes Authors.
 * Modified by IBM Authors.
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
 */

package handler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	klog "k8s.io/klog/v2"

	conf "github.com/ibm-aiu/dra-driver-spyre/internal/handler/config"
	cst "github.com/ibm-aiu/dra-driver-spyre/pkg/const"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/flags"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/types"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/utils"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

const (
	cdiVendor = "k8s." + cst.DriverName
	cdiClass  = "spyre"
	cdiKind   = cdiVendor + "/" + cdiClass

	cdiCommonDeviceName = "common"
)

var (
	vfioMount = cdispec.DeviceNode{
		Path:        "/dev/vfio/vfio",
		HostPath:    "/dev/vfio/vfio",
		Permissions: "mrw",
	}
	extChoices = []string{".yaml", ".json"}
)

type CDIHandler struct {
	cache         *cdiapi.Cache
	root          string
	configHandler *conf.ConfigHandler
}

func NewCDIHandler(config *flags.Config) (*CDIHandler, error) {
	cdiRoot := config.Flags.CDIRoot
	cache, err := cdiapi.NewCache(
		cdiapi.WithSpecDirs(cdiRoot),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create a new CDI cache: %w", err)
	}
	configHandler, err := conf.InitConfigMount()
	if err != nil {
		return nil, fmt.Errorf("unable to init a config handler: %w", err)
	}
	handler := &CDIHandler{
		cache:         cache,
		root:          cdiRoot,
		configHandler: configHandler,
	}
	if err != nil {
		klog.Warningf("unable to clean pending config folder: %v", err)
	}
	return handler, nil
}

// CreateCommonSpecFile creates a default spec file.
func (cdi *CDIHandler) CreateCommonSpecFile() error {
	spec := &cdispec.Spec{
		Kind: cdiKind,
		Devices: []cdispec.Device{
			{
				Name: cdiCommonDeviceName,
				ContainerEdits: cdispec.ContainerEdits{
					Env: []string{
						fmt.Sprintf("KUBERNETES_NODE_NAME=%s", os.Getenv("NODE_NAME")),
						fmt.Sprintf("DRA_RESOURCE_DRIVER_NAME=%s", cst.DriverName),
					},
				},
			},
		},
	}

	minVersion, err := cdiapi.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	specName, err := cdiapi.GenerateNameForTransientSpec(spec, cdiCommonDeviceName)
	if err != nil {
		return fmt.Errorf("failed to generate Spec name: %w", err)
	}

	return cdi.cache.WriteSpec(spec, specName)
}

// CreateClaimSpecFile generates CDI spec.
// cdi spec file is created in /var/run/cdi by default.
// This function is called at Prepare.
// A claim may contain both PF and VF devices (e.g. card management).
// In that case, env variables are set per product ID and the PF config is used.
func (cdi *CDIHandler) CreateClaimSpecFile(claimUID string, devices types.PreparedDevices) (*cdispec.Spec, error) { //nolint:lll
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, claimUID)

	spec := &cdispec.Spec{
		Kind:    cdiKind,
		Devices: []cdispec.Device{},
	}

	deviceIDs := GetDeviceIDs(devices)
	pfIDs, vfIDs := splitDeviceIDsByProductID(devices)

	// PF config takes precedence when PF and VF are mixed.
	configProductId := types.ProductIDVf
	if len(pfIDs) > 0 {
		configProductId = types.ProductIDPf
	}
	configMounts, err := cdi.configHandler.GetConfigMetricsMount(configProductId, deviceIDs)
	if err != nil {
		return spec, fmt.Errorf("failed to get config mounts: %w", err)
	}
	commonEnvs := make([]string, 0, 2)
	if len(pfIDs) > 0 {
		commonEnvs = append(commonEnvs, GetDeviceEnvs(types.ProductIDPf, pfIDs))
	}
	if len(vfIDs) > 0 {
		commonEnvs = append(commonEnvs, GetDeviceEnvs(types.ProductIDVf, vfIDs))
	}
	for _, mnt := range configMounts {
		if mnt.ContainerPath != utils.GetConfigContainerPath() {
			continue
		}
		metricsEnv, err := conf.GetMetricsPathEnv(mnt.HostPath)
		if err != nil {
			return spec, fmt.Errorf("failed to get metrics path env: %w", err)
		}
		if metricsEnv != "" {
			commonEnvs = append(commonEnvs, metricsEnv)
		}
	}
	for i, device := range devices {
		envs := make([]string, 0, 1)
		envs = append(envs, fmt.Sprintf("AIU_DEVICE_%d=%s", i, device.PciAddress))
		cdiDevice := cdispec.Device{
			Name: device.DeviceName,
			ContainerEdits: cdispec.ContainerEdits{
				Env:         envs,
				DeviceNodes: device.CDIDeviceSpec,
			},
		}
		spec.Devices = append(spec.Devices, cdiDevice)
	}
	klog.Infof("Common Envs: %v", commonEnvs)
	for _, mnt := range configMounts {
		klog.Infof("Mount: %s -> %s", mnt.HostPath, mnt.ContainerPath)
	}
	spec.ContainerEdits = cdispec.ContainerEdits{
		Mounts: configMounts,
		Env:    commonEnvs,
	}
	if !utils.IsPseudoDeviceMode() {
		spec.ContainerEdits.DeviceNodes = []*cdispec.DeviceNode{&vfioMount}
	}

	minVersion, err := cdiapi.MinimumRequiredVersion(spec)
	if err != nil {
		return spec, fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	return spec, cdi.cache.WriteSpec(spec, specName)
}

// DeleteClaimSpec deletes CDI spec file generated by CreateClaimSpecFile.
// This function is called at Unprepare.
func (cdi *CDIHandler) DeleteClaimSpec(claimUID string) error {
	// clean config files from spec
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, claimUID)
	return cdi.cache.RemoveSpec(specName)
}

// ReadSpec returns cdi spec from claimUID
func (cdi *CDIHandler) ReadSpec(claimUID string) (*cdiapi.Spec, error) {
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, claimUID)
	specFilePath, err := cdi.getSpecFilePath(specName)
	if err != nil {
		return nil, err
	}
	return cdiapi.ReadSpec(specFilePath, 0)
}

func (cdi *CDIHandler) getSpecFilePath(specName string) (string, error) {
	path := filepath.Join(cdi.root, specName)
	var err error
	for _, ext := range extChoices {
		pathWithExt := path + ext
		_, err = os.Stat(pathWithExt)
		if !os.IsNotExist(err) {
			return pathWithExt, nil
		}
	}
	return "", err
}

// GetClaimDevices parses device IDs to qualified cdi devices (prefixed with vendor and class)
func GetClaimDevices(devices []string) []string {
	cdiDevices := make([]string, 0, 1+len(devices))
	cdiDevices = append(cdiDevices, cdiparser.QualifiedName(cdiVendor, cdiClass, cdiCommonDeviceName))

	for _, device := range devices {
		cdiDevice := cdiparser.QualifiedName(cdiVendor, cdiClass, device)
		cdiDevices = append(cdiDevices, cdiDevice)
	}

	return cdiDevices
}

// GetDeviceIDs returns device ids from prepared devices' information.
func GetDeviceIDs(devices types.PreparedDevices) []string {
	deviceIDs := make([]string, 0, len(devices))
	for _, device := range devices {
		deviceIDs = append(deviceIDs, device.PciAddress)
	}
	return deviceIDs
}

// splitDeviceIDsByProductID returns PCI addresses of PF and VF devices separately.
func splitDeviceIDsByProductID(devices types.PreparedDevices) (pfIDs, vfIDs []string) {
	for _, device := range devices {
		if device.ProductID == types.ProductIDVf {
			vfIDs = append(vfIDs, device.PciAddress)
		} else {
			pfIDs = append(pfIDs, device.PciAddress)
		}
	}
	return pfIDs, vfIDs
}

// GetDeviceEnvs returns an environment variable for the assigned devices.
// The key is PCIDEVICE_IBM_COM_AIU_PF for PF devices and PCIDEVICE_IBM_COM_AIU_VF for VF devices.
func GetDeviceEnvs(productId types.ProductID, deviceIDs []string) string {
	key := cst.DeviceEnvKey
	if productId == types.ProductIDVf {
		key = cst.DeviceEnvKeyVf
	}
	values := ""
	lastIndex := len(deviceIDs) - 1
	for i, s := range deviceIDs {
		values += s
		if i == lastIndex {
			break
		}
		values += ","
	}
	return fmt.Sprintf("%s=%s", key, values)
}

// CleanZombieConfigFolders removes all config and metrics folders (named by unique ID)
// that are not referred in any CDI spec, i.e., not used by any running pod.
// Each of the config and metrics base folders is checked independently
// so that an orphan in one folder is removed even if its counterpart is already gone.
func (cdi *CDIHandler) CleanZombieConfigFolders() error {
	existingMounts := make(map[string]bool)
	// Walk through the directory
	err := filepath.Walk(cdi.root, func(path string, info os.FileInfo, err error) error {
		// skip filepath walk error
		if err != nil {
			return err
		}

		// Check if it's a directory and not the base directory itself
		if path != cdi.root {
			spec, err := cdiapi.ReadSpec(path, 0)
			if err != nil {
				klog.Infof("failed to read spec from %s: %v", path, err)
				// skip spec read error
				return nil
			}
			for _, pluginMnt := range spec.ContainerEdits.Mounts {
				existingMounts[pluginMnt.HostPath] = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	klog.Infof("existing mount path: %v", existingMounts)
	// Collect unique IDs referred by specs from either config or metrics mount.
	inUseIDs := make(map[string]bool, len(existingMounts))
	for mntPath := range existingMounts {
		inUseIDs[filepath.Base(mntPath)] = true
	}
	var errs []error
	for _, baseHostPath := range []string{utils.GetConfigHostPath(), utils.GetMetricsHostPath()} {
		if err := cleanUnusedFolders(baseHostPath, inUseIDs); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cleanUnusedFolders removes sub-folders of baseHostPath whose name is not in inUseIDs.
func cleanUnusedFolders(baseHostPath string, inUseIDs map[string]bool) error {
	entries, err := os.ReadDir(baseHostPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	klog.Infof("host folders in %s: %v", baseHostPath, entries)
	for _, entry := range entries {
		if inUseIDs[entry.Name()] {
			continue
		}
		deleteMountedPath(filepath.Join(baseHostPath, entry.Name()))
	}
	return nil
}

// DeleteConfigFile removes generated senlig config file.
// This function is called at Unprepare.
func (cdi *CDIHandler) DeleteConfigFile(spec cdiapi.Spec) {
	mnts := spec.ContainerEdits.Mounts
	for _, mnt := range mnts {
		if IsHostMountedFile(mnt.ContainerPath) {
			deleteMountedPath(mnt.HostPath)
		}
	}
}

// IsHostMountedFile checks if the current mounted path match the config/metrics path.
func IsHostMountedFile(containerPath string) bool {
	return containerPath == utils.GetConfigContainerPath() || containerPath == utils.GetMetricsContainerPath()
}

func deleteMountedPath(path string) {
	if err := os.RemoveAll(path); err != nil {
		klog.Errorf("failed to clean %s", path)
	} else {
		klog.Infof("clean unmounted %s", path)
	}
}
