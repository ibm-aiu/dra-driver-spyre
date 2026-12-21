// (C) Copyright IBM Corp. 2025,2026
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package discovery

import (
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/ibm-aiu/dra-driver-spyre/pkg/topology"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/topology/types/pcitopo"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/types"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/utils"
	"github.com/jaypipes/ghw"
	klog "k8s.io/klog/v2"
)

const (
	maxVendorNameLen  = 20
	maxProductNameLen = 40
	classIDBaseInt    = 16
	classIDBitSize    = 64

	// sriovVFArch is the architecture where SR-IOV VFs appear at function index .0
	// rather than .1/.2, so auto-generation of .1/.2 VF pseudo-devices must be skipped.
	sriovVFArch = "s390x"
)

var (
	/*
		Supported PCI Device Classes. ref: https://pci-ids.ucw.cz/read/PD
		12	Processing accelerators

		Processing accelerators subclasses. ref: https://pci-ids.ucw.cz/read/PD/12
		00	Processing accelerators
		01	AI Inference Accelerator
	*/
	supportedDeviceCodes = []int64{0x00, 0x12}
	supportedDrivers     = []string{"vfio-pci"}
	supportedVendors     = []string{"1014"}
	supportedProductIDs  = []string{"06a7", "06a8"}
)

type DeviceDiscovery struct {
	topologyFile           string
	disableVirtualFunction bool
}

func NewDeviceDiscovery(topologyFile string, disableVirtualFunction bool) (*DeviceDiscovery, error) {
	return &DeviceDiscovery{
		topologyFile:           topologyFile,
		disableVirtualFunction: disableVirtualFunction,
	}, nil
}

// GetAllocatableDevices discovers the current allocatable devices.
// It is called at NewDeviceState and periodically afterwards to detect hardware changes.
func (d *DeviceDiscovery) GetAllocatableDevices() (types.AllocatableDevices, error) {
	var devices []*ghw.PCIDevice
	topo, err := topology.GetPciTopology(d.topologyFile)
	if utils.IsPseudoDeviceMode() {
		devices = d.discoverPseudoDevices(topo, err)
	} else {
		var err error
		devices, err = d.discoverTargetDevices()
		if err != nil {
			return nil, fmt.Errorf("failed to discover target devices: %w", err)
		}
	}
	if len(devices) == 0 {
		klog.Warningf("discoverDevices(): no PCI device found")
	}
	// Keep a stable order: the device index attribute follows it, and repeated discovery
	// of unchanged hardware must not look like a change (and trigger a republish).
	slices.SortFunc(devices, func(a, b *ghw.PCIDevice) int { return strings.Compare(a.Address, b.Address) })
	return types.NewAllocatableDevices(devices, topo, d.disableVirtualFunction), nil
}

func (d *DeviceDiscovery) discoverPseudoDevices(topo *pcitopo.Pcitopo, topoErr error) []*ghw.PCIDevice {
	if topo != nil {
		return d.generatePseudoDevicesFromTopo(topo)
	}
	klog.Warningf("cannot get PCI topology config: %v, use default pseudo devices", topoErr)
	return defaultPseudoDevices()
}

func (d *DeviceDiscovery) generatePseudoDevicesFromTopo(topo *pcitopo.Pcitopo) []*ghw.PCIDevice {
	capacity := len(topo.GetDevices()) + len(topo.SpyreVfDevices)
	devices := make([]*ghw.PCIDevice, 0, capacity)
	pseudoNumMap := pcitopo.GenerateNumaInfoMapFromTopo(*topo)
	for _, dev := range topo.GetDevices() {
		numa := lookupNuma(pseudoNumMap, dev)
		devices = append(devices, types.GeneratePseudoDevice(dev, types.ProductIDPf, numa))
	}
	for vfAddr := range topo.SpyreVfDevices {
		numa := lookupNuma(pseudoNumMap, vfAddr)
		devices = append(devices, types.GeneratePseudoDevice(vfAddr, types.ProductIDVf, numa))
	}
	// For each PF, ensure .1 and .2 VF pseudo-devices exist.
	// s390x VFs appear at function index .0, so skip auto-generation on that arch.
	if runtime.GOARCH == sriovVFArch {
		return devices
	}
	for _, pfAddr := range topo.GetDevices() {
		dot := strings.LastIndex(pfAddr, ".")
		if dot < 0 {
			continue
		}
		base := pfAddr[:dot]
		for _, funcIdx := range []string{"1", "2"} {
			vfAddr := base + "." + funcIdx
			if _, exists := topo.SpyreVfDevices[vfAddr]; !exists {
				numa := lookupNuma(pseudoNumMap, pfAddr)
				devices = append(devices, types.GeneratePseudoDevice(vfAddr, types.ProductIDVf, numa))
			}
		}
	}
	return devices
}

func lookupNuma(pseudoNumMap map[string]string, pciAddr string) int {
	if numaStr, found := pseudoNumMap[pciAddr]; found {
		if n, err := strconv.Atoi(numaStr); err == nil {
			return n
		}
	}
	return 0
}

func defaultPseudoDevices() []*ghw.PCIDevice {
	return []*ghw.PCIDevice{
		// spyre_pf devices
		types.GeneratePseudoDevice("0000:1a:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:1c:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:1d:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:1e:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:3d:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:3f:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:40:00.0", types.ProductIDPf, 0),
		types.GeneratePseudoDevice("0000:41:00.0", types.ProductIDPf, 0),
	}
}

// discoverTargetDevices lists all devices from hwloc and filters only target device codes
func (dp *DeviceDiscovery) discoverTargetDevices() ([]*ghw.PCIDevice, error) {
	targetDeviceList := make([]*ghw.PCIDevice, 0)
	devices, err := listDevices()
	if err != nil {
		return targetDeviceList, fmt.Errorf("failed to list devices: %w", err)
	}
	for _, device := range devices {
		if !isSupportedDevice(device) {
			continue
		}
		// Do not advertise a device whose vfio device file cannot be resolved.
		// This also rejects vfio-noiommu groups, which bypass IOMMU DMA isolation.
		if _, _, err := utils.GetVFIODeviceFile(device.Address); err != nil {
			klog.Warningf("skipping device %s: %v", device.Address, err)
			continue
		}
		vendor := device.Vendor
		vendorName := vendor.Name
		if len(vendor.Name) > maxVendorNameLen {
			vendorName = string([]byte(vendorName)[0:17]) + "..."
		}
		product := device.Product
		productName := product.Name
		if len(product.Name) > maxProductNameLen {
			productName = string([]byte(productName)[0:37]) + "..."
		}
		klog.Infof("device address: %-12s, classID: %-12s, vendor: %s (%-20s), product: %s (%-40s), driver: %s",
			device.Address, device.Class.ID, vendor.ID, vendorName, product.ID, productName, device.Driver)
		targetDeviceList = append(targetDeviceList, device)
	}
	return targetDeviceList, nil
}

// listDevices calls ghw module and lists all pci devices
func listDevices() ([]*ghw.PCIDevice, error) {
	pci, err := ghw.PCI()
	if err != nil {
		return nil, fmt.Errorf("discoverDevices(): error getting PCI info: %v", err)
	}
	devices := pci.Devices
	if len(devices) == 0 {
		klog.Warningf("discoverDevices(): no PCI device found")
	}
	return devices, nil
}

func isSupportedDevice(device *ghw.PCIDevice) bool {
	devClass, err := strconv.ParseInt(device.Class.ID, classIDBaseInt, classIDBitSize)
	if err != nil {
		klog.Warningf("failed to parse device class: %v, skip", err)
		return false
	}
	if !slices.Contains(supportedDeviceCodes, devClass) {
		return false
	}
	if !slices.Contains(supportedProductIDs, device.Product.ID) {
		return false
	}
	if !slices.Contains(supportedDrivers, device.Driver) {
		return false
	}
	if !slices.Contains(supportedVendors, device.Vendor.ID) {
		return false
	}
	return true
}
