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

package state

import (
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/ibm-aiu/dra-driver-spyre/internal/discovery"
	"github.com/ibm-aiu/dra-driver-spyre/internal/handler"
	conf "github.com/ibm-aiu/dra-driver-spyre/internal/handler/config"
	cst "github.com/ibm-aiu/dra-driver-spyre/pkg/const"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/flags"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/topology"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/types"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	klog "k8s.io/klog/v2"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"

	configapi "github.com/ibm-aiu/dra-driver-spyre/api/ibm.com/resource/spyre/v1alpha1"
)

type DeviceState struct {
	mu                sync.Mutex
	CDI               *handler.CDIHandler
	Allocatable       types.AllocatableDevices
	checkpointManager checkpointmanager.CheckpointManager
	deviceDiscovery   *discovery.DeviceDiscovery
}

func NewDeviceState(config *flags.Config) (*DeviceState, error) {
	topologyFile := config.Flags.DiscoveryConfig.TopologyFilepath
	if topologyFile == "" {
		topologyFile = topology.GetTopologyFile()
	}
	deviceDiscovery, err := discovery.NewDeviceDiscovery(topologyFile, config.Flags.DiscoveryConfig.DisableVirtualFunction)
	if err != nil {
		return nil, fmt.Errorf("error device discovery initialization: %v", err)
	}
	allocatable, err := deviceDiscovery.GetAllocatableDevices()
	if err != nil {
		return nil, fmt.Errorf("error get allocatable devices: %w", err)
	}

	cdi, err := handler.NewCDIHandler(config)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %v", err)
	}
	err = cdi.CreateCommonSpecFile()
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for common edits: %v", err)
	}
	err = cdi.CleanZombieConfigFolders()
	if err != nil {
		klog.Warningf("failed to clean zombie senlib config folder: %v", err)
	}
	checkpointManager, err := checkpointmanager.NewCheckpointManager(cst.DriverPluginPath)
	if err != nil {
		return nil, fmt.Errorf("unable to create checkpoint manager: %v", err)
	}

	state := &DeviceState{
		CDI:               cdi,
		Allocatable:       allocatable,
		checkpointManager: checkpointManager,
		deviceDiscovery:   deviceDiscovery,
	}

	checkpoints, err := state.checkpointManager.ListCheckpoints()
	if err != nil {
		return nil, fmt.Errorf("unable to list checkpoints: %v", err)
	}

	for _, c := range checkpoints {
		if c == cst.DriverPluginCheckpointFile {
			return state, nil
		}
	}

	err = state.SetNewCheckPoint()
	return state, err
}

// SetDeviceDiscovery replaces the device discovery, primarily for testing.
func (s *DeviceState) SetDeviceDiscovery(d *discovery.DeviceDiscovery) {
	s.deviceDiscovery = d
}

// RefreshAllocatable rediscovers the allocatable devices and replaces the current set.
// The device state attribute of devices that still exist is preserved.
// A device that is no longer discovered is kept and reported with the REMOVED device state,
// until it is discovered again.
// It returns true if the set of published devices (names or attributes) changed.
func (s *DeviceState) RefreshAllocatable() (bool, error) {
	discovered, err := s.deviceDiscovery.GetAllocatableDevices()
	if err != nil {
		return false, fmt.Errorf("error get allocatable devices: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for name, device := range discovered {
		current, found := s.Allocatable[name]
		if !found {
			continue
		}
		// A device that comes back after being removed starts again from the discovered (ONLINE) state.
		if stateAttr, ok := current.Attributes[types.DeviceStateAttribute]; ok && !isRemoved(current) {
			device.Attributes[types.DeviceStateAttribute] = stateAttr
		}
	}
	for name, current := range s.Allocatable {
		if _, found := discovered[name]; !found {
			discovered[name] = withDeviceState(current, types.DeviceStateRemoved)
		}
	}

	if len(discovered) == len(s.Allocatable) {
		same := true
		for name, device := range discovered {
			current, found := s.Allocatable[name]
			if !found || !reflect.DeepEqual(current.Device, device.Device) {
				same = false
				break
			}
		}
		if same {
			return false, nil
		}
	}
	for name, device := range discovered {
		if isRemoved(device) {
			if current, found := s.Allocatable[name]; !found || !isRemoved(current) {
				klog.Infof("Device %s is removed", name)
			}
		}
	}
	s.Allocatable = discovered
	return true, nil
}

func isRemoved(device types.SpyreDevice) bool {
	attr, ok := device.Attributes[types.DeviceStateAttribute]
	return ok && attr.StringValue != nil && *attr.StringValue == types.DeviceStateRemoved
}

// withDeviceState returns a copy of the device with the given device state attribute.
// The attribute map is copied so slices already handed to the resourceslice controller are not mutated.
func withDeviceState(device types.SpyreDevice, state string) types.SpyreDevice {
	attributes := make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, len(device.Attributes)+1)
	for k, v := range device.Attributes {
		attributes[k] = v
	}
	attributes[types.DeviceStateAttribute] = types.GetStringDeviceAttribute(state)
	device.Attributes = attributes
	return device
}

// AllocatableSnapshot returns a copy of the current allocatable devices that are present on the node.
// Removed devices are excluded so that they are not registered with the health service.
func (s *DeviceState) AllocatableSnapshot() types.AllocatableDevices {
	s.mu.Lock()
	defer s.mu.Unlock()

	snapshot := make(types.AllocatableDevices, len(s.Allocatable))
	for name, device := range s.Allocatable {
		if isRemoved(device) {
			continue
		}
		snapshot[name] = device
	}
	return snapshot
}

// UpdateDeviceStates sets the device state attribute of the allocatable devices
// keyed by PCI address (devices not listed are left untouched).
// It returns true if any attribute value changed.
func (s *DeviceState) UpdateDeviceStates(states map[string]string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for name, device := range s.Allocatable {
		newState, found := states[device.GetPciAddr()]
		if !found {
			continue
		}
		// A removed device is no longer present, so a (possibly stale) health report must not revive it.
		// It is set back to ONLINE only when rediscovery finds it again.
		if isRemoved(device) {
			continue
		}
		if current, ok := device.Attributes[types.DeviceStateAttribute]; ok && current.StringValue != nil && *current.StringValue == newState {
			continue
		}
		// Copy the attribute map so slices already handed to the resourceslice controller are not mutated.
		attributes := make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, len(device.Attributes))
		for k, v := range device.Attributes {
			attributes[k] = v
		}
		attributes[types.DeviceStateAttribute] = types.GetStringDeviceAttribute(newState)
		device.Attributes = attributes
		s.Allocatable[name] = device
		klog.Infof("Device %s state changed to %s", name, newState)
		changed = true
	}
	return changed
}

// Devices returns a snapshot of the allocatable devices to be published in a ResourceSlice.
func (s *DeviceState) Devices() []resourceapi.Device {
	s.mu.Lock()
	defer s.mu.Unlock()

	devices := make([]resourceapi.Device, 0, len(s.Allocatable))
	for _, device := range s.Allocatable {
		devices = append(devices, *device.DeepCopy())
	}
	return devices
}

// SetNewCheckPoint creates an empty checkpoint file on disk.
func (s *DeviceState) SetNewCheckPoint() error {
	checkpoint := newCheckpoint()
	if err := s.checkpointManager.CreateCheckpoint(cst.DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to create new checkpoint: %v", err)
	}

	return nil
}

// SetCheckpointManager replaces the checkpoint manager, primarily for testing with a temporary directory.
func (s *DeviceState) SetCheckpointManager(cpManager checkpointmanager.CheckpointManager) {
	s.checkpointManager = cpManager
}

func (s *DeviceState) Prepare(claim *resourceapi.ResourceClaim) ([]*drapbv1.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	claimUID := string(claim.UID)

	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(cst.DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to get checkpoint on prepare: %v", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	if preparedClaims[claimUID] != nil {
		return preparedClaims[claimUID].GetDevices(), nil
	}

	preparedDevices, err := s.prepareDevices(claim)
	if err != nil {
		return nil, fmt.Errorf("prepare failed: %v", err)
	}
	spec, err := s.CDI.CreateClaimSpecFile(claimUID, preparedDevices)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %v", err)
	}
	klog.Infof("Create CDI spec: %v", spec)

	if pod := getReservedPod(claim); pod != nil {
		mntHostPaths := make([]string, 0, len(spec.ContainerEdits.Mounts))
		for _, mnt := range spec.ContainerEdits.Mounts {
			mntHostPaths = append(mntHostPaths, mnt.HostPath)
		}
		if err := conf.WritePodInfo(mntHostPaths, *pod); err != nil {
			return nil, fmt.Errorf("unable to write pod info for claim: %v", err)
		}
	} else {
		klog.Warningf("claim %s is not reserved for any pod, skip writing pod info", claimUID)
	}

	preparedClaims[claimUID] = preparedDevices
	if err := s.checkpointManager.CreateCheckpoint(cst.DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync current checkpoint: %v", err)
	}

	return preparedClaims[claimUID].GetDevices(), nil
}

func (s *DeviceState) Unprepare(claimUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(cst.DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to get checkpoint on unprepare: %v", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	if preparedClaims[claimUID] == nil {
		return nil
	}

	s.unprepareDevices(claimUID, preparedClaims[claimUID])

	// Remove the claim from the checkpoint and persist it to disk before deleting
	// the CDI spec file. This ordering ensures that if the process crashes between
	// these two steps, the claim is already gone from the checkpoint on restart.
	// The orphaned CDI spec file left behind is harmless and can be cleaned up by
	// CleanZombieConfigFolders. The reverse order would leave a checkpoint entry
	// referencing a missing spec, which is harder to recover from.
	delete(preparedClaims, claimUID)
	if err := s.checkpointManager.CreateCheckpoint(cst.DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync to checkpoint: %v", err)
	}

	if err := s.CDI.DeleteClaimSpec(claimUID); err != nil {
		return fmt.Errorf("unable to delete CDI spec file for claim: %v", err)
	}

	return nil
}

// getReservedPod returns the pod (name and namespace only) that the claim is reserved for,
// or nil if the claim is not reserved for any pod.
func getReservedPod(claim *resourceapi.ResourceClaim) *corev1.Pod {
	for _, ref := range claim.Status.ReservedFor {
		if ref.Resource == "pods" {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: claim.Namespace}}
		}
	}
	return nil
}

func (s *DeviceState) prepareDevices(claim *resourceapi.ResourceClaim) (types.PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}

	// Walk through each device allocation and prepare it.
	var preparedDevices types.PreparedDevices
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != cst.DriverName {
			continue
		}
		allocatableDevice, exists := s.Allocatable[result.Device]
		if !exists {
			return nil, fmt.Errorf("requested device is not allocatable: %v", result.Device)
		}
		config := configapi.DefaultParams()
		device := &types.PreparedDevice{
			ProductID: allocatableDevice.ProductID,
			Device: drapbv1.Device{
				RequestNames: []string{result.Request},
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CdiDeviceIds: handler.GetClaimDevices([]string{result.Device}),
			},
			Config:        config.Config,
			PciAddress:    allocatableDevice.GetPciAddr(),
			CDIDeviceSpec: allocatableDevice.GetCDIDeviceSpec(),
		}

		// Apply any requested configuration here.
		//
		// In this example driver there is nothing to do at this point, but a
		// real driver would likely need to do some sort of hardware
		// configuration , based on the config that has been passed in.
		if err := device.ApplyConfig(); err != nil {
			return nil, fmt.Errorf("error applying GPU config: %v", err)
		}
		preparedDevices = append(preparedDevices, device)
	}

	return preparedDevices, nil
}

func (s *DeviceState) unprepareDevices(claimUID string, devices types.PreparedDevices) {
	deviceIDs := handler.GetDeviceIDs(devices)
	klog.Infof("Unprepare devices: %v", deviceIDs)
	spec, err := s.CDI.ReadSpec(claimUID)
	if err != nil {
		klog.Warningf("unable to read spec claim %s: %v, cannot delete config file", claimUID, err)
	}
	if spec != nil {
		s.CDI.DeleteConfigFile(*spec)
	}
}

// GetOpaqueDeviceConfigs returns an ordered list of configs specified for a device request in a resource claim.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the specified request for this driver will be
// returned in order of precedence (from lowest to highest). If no config is
// found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName,
	request string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]runtime.Object, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceConfiguration
	var claimConfigs []resourceapi.DeviceConfiguration
	candidateConfigs := make([]resourceapi.DeviceConfiguration, 0, len(possibleConfigs))
	for _, config := range possibleConfigs {
		// If the config is for specific requests and the current request isn't
		// one of those, the config can be ignored.
		if len(config.Requests) != 0 && !slices.Contains(config.Requests, request) {
			continue
		}
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config.DeviceConfiguration)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config.DeviceConfiguration)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	resultConfigs := []runtime.Object{}
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		c, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfigs = append(resultConfigs, c)
	}

	return resultConfigs, nil
}

func GetProductID(device resourceapi.Device) {

}
