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

package driver_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ibm-aiu/dra-driver-spyre/internal/discovery"
	"github.com/ibm-aiu/dra-driver-spyre/internal/driver"
	"github.com/ibm-aiu/dra-driver-spyre/internal/health"
	"github.com/ibm-aiu/dra-driver-spyre/internal/state"
	cst "github.com/ibm-aiu/dra-driver-spyre/pkg/const"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/types"
	"github.com/ibm-aiu/dra-driver-spyre/pkg/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"
)

// fakePublisher records the resources the driver publishes.
type fakePublisher struct {
	mu        sync.Mutex
	published []resourceslice.DriverResources
	err       error
}

func (f *fakePublisher) PublishResources(_ context.Context, resources resourceslice.DriverResources) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.published = append(f.published, resources)
	return nil
}

func (f *fakePublisher) Stop() {}

func (f *fakePublisher) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakePublisher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.published)
}

// lastDeviceNames returns the names of the devices in the most recent publish.
func (f *fakePublisher) lastDeviceNames(pool string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.published) == 0 {
		return nil
	}
	var names []string
	for _, slice := range f.published[len(f.published)-1].Pools[pool].Slices {
		for _, device := range slice.Devices {
			names = append(names, device.Name)
		}
	}
	return names
}

func (f *fakePublisher) lastDevice(pool, name string) (resourceapi.Device, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.published) == 0 {
		return resourceapi.Device{}, false
	}
	for _, slice := range f.published[len(f.published)-1].Pools[pool].Slices {
		for _, device := range slice.Devices {
			if device.Name == name {
				return device, true
			}
		}
	}
	return resourceapi.Device{}, false
}

var _ = Describe("Rediscovery", func() {
	const (
		nodeName = "test-node"
		pf1      = "0000:1a:00.0"
		pf2      = "0000:1c:00.0"
	)

	var (
		topoFile  string
		publisher *fakePublisher
		d         *driver.Driver
	)

	writeTopology := func(pfAddrs ...string) {
		content := `{"devices":{`
		for i, addr := range pfAddrs {
			if i > 0 {
				content += ","
			}
			content += `"` + addr + `":{"name":"IBM Device 06a7 (rev 01)","linkspeed":"20.0 GB/s","peers":{}}`
		}
		content += `}}`
		Expect(os.WriteFile(topoFile, []byte(content), 0600)).To(Succeed())
	}

	BeforeEach(func() {
		GinkgoT().Setenv(cst.PseudoDeviceModeKey, cst.ModeEnabledValue)
		topoFile = filepath.Join(GinkgoT().TempDir(), "topo.json")
		writeTopology(pf1)

		deviceDiscovery, err := discovery.NewDeviceDiscovery(topoFile, false)
		Expect(err).NotTo(HaveOccurred())
		allocatable, err := deviceDiscovery.GetAllocatableDevices()
		Expect(err).NotTo(HaveOccurred())
		Expect(allocatable).To(HaveKey(utils.PciAddressToDeviceName(pf1)))

		s := &state.DeviceState{Allocatable: allocatable}
		s.SetDeviceDiscovery(deviceDiscovery)

		publisher = &fakePublisher{}
		d = driver.NewDriverWithPublisher(s, publisher, nodeName)
		Expect(d.PublishResources(context.Background())).To(Succeed())
		Expect(publisher.count()).To(Equal(1))
	})

	It("does not republish when nothing changed", func() {
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(1))
	})

	It("republishes the ResourceSlice with the new device once it appears", func() {
		newDevice := utils.PciAddressToDeviceName(pf2)
		Expect(publisher.lastDeviceNames(nodeName)).NotTo(ContainElement(newDevice))

		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())

		Expect(publisher.count()).To(Equal(2))
		Expect(publisher.lastDeviceNames(nodeName)).To(ContainElements(utils.PciAddressToDeviceName(pf1), newDevice))
	})

	deviceStateOf := func(addr string) string {
		device, found := publisher.lastDevice(nodeName, utils.PciAddressToDeviceName(addr))
		Expect(found).To(BeTrue(), "device %s not published", addr)
		Expect(device.Attributes[types.DeviceStateAttribute].StringValue).NotTo(BeNil())
		return *device.Attributes[types.DeviceStateAttribute].StringValue
	}

	It("republishes the removed device with the REMOVED state instead of dropping it", func() {
		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(2))
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateOnline))

		writeTopology(pf1)
		d.Rediscover(context.Background())

		Expect(publisher.count()).To(Equal(3))
		Expect(deviceStateOf(pf1)).To(Equal(types.DeviceStateOnline))
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateRemoved))

		By("not republishing again while the device stays removed")
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(3))
	})

	It("changes a removed device back to ONLINE when it comes back", func() {
		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())
		writeTopology(pf1)
		d.Rediscover(context.Background())
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateRemoved))
		Expect(publisher.count()).To(Equal(3))

		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())

		Expect(publisher.count()).To(Equal(4))
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateOnline))
	})

	It("keeps IN_ERROR of an existing device and publishes a newly detected device as ONLINE", func() {
		Expect(d.State().UpdateDeviceStates(map[string]string{pf1: "IN_ERROR"})).To(BeTrue())
		Expect(d.PublishResources(context.Background())).To(Succeed())
		Expect(deviceStateOf(pf1)).To(Equal("IN_ERROR"))

		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())

		Expect(deviceStateOf(pf1)).To(Equal("IN_ERROR"))
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateOnline))

		By("the state a restarted health monitor starts from")
		snapshot := d.State().AllocatableSnapshot()
		Expect(health.StateNames(health.InitHealthInfo(snapshot))).To(And(
			HaveKeyWithValue(pf1, "IN_ERROR"),
			HaveKeyWithValue(pf2, "ONLINE"),
		))
	})

	It("transitions IN_ERROR -> REMOVED -> ONLINE when an errored device is removed and comes back", func() {
		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())

		By("reporting the device as IN_ERROR")
		Expect(d.State().UpdateDeviceStates(map[string]string{pf2: "IN_ERROR"})).To(BeTrue())
		Expect(d.PublishResources(context.Background())).To(Succeed())
		Expect(deviceStateOf(pf2)).To(Equal("IN_ERROR"))

		By("removing the device")
		writeTopology(pf1)
		d.Rediscover(context.Background())
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateRemoved))

		By("bringing the device back")
		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())
		Expect(deviceStateOf(pf2)).To(Equal(types.DeviceStateOnline))
	})

	It("does not let a stale health report revive a removed device", func() {
		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())
		writeTopology(pf1)
		d.Rediscover(context.Background())

		Expect(d.State().UpdateDeviceStates(map[string]string{pf2: types.DeviceStateOnline})).To(BeFalse())
		Expect(d.State().Devices()).To(ContainElement(HaveField("Name", utils.PciAddressToDeviceName(pf2))))
		Expect(d.State().AllocatableSnapshot()).NotTo(HaveKey(utils.PciAddressToDeviceName(pf2)))
	})

	It("keeps the reported device state of existing devices across a rediscovery", func() {
		Expect(d.State().UpdateDeviceStates(map[string]string{pf1: "IN_ERROR"})).To(BeTrue())

		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())

		device, found := publisher.lastDevice(nodeName, utils.PciAddressToDeviceName(pf1))
		Expect(found).To(BeTrue())
		Expect(device.Attributes[types.DeviceStateAttribute].StringValue).To(HaveValue(Equal("IN_ERROR")))
		newDevice, found := publisher.lastDevice(nodeName, utils.PciAddressToDeviceName(pf2))
		Expect(found).To(BeTrue())
		Expect(newDevice.Attributes[types.DeviceStateAttribute].StringValue).To(HaveValue(Equal(types.DeviceStateOnline)))
	})

	It("retries publishing a discovered change after a publish failure", func() {
		publisher.setErr(errors.New("publish failed"))

		writeTopology(pf1, pf2)
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(1))

		By("publishing succeeds on the next rediscovery although the devices no longer differ")
		publisher.setErr(nil)
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(2))
		Expect(publisher.lastDeviceNames(nodeName)).To(ContainElement(utils.PciAddressToDeviceName(pf2)))

		By("not republishing once the pending change was published")
		d.Rediscover(context.Background())
		Expect(publisher.count()).To(Equal(2))
	})

	It("republishes from the periodic loop and stops on context cancellation", func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.RediscoverLoop(ctx, 10*time.Millisecond)
		}()

		writeTopology(pf1, pf2)
		Eventually(publisher.count).Should(BeNumerically(">=", 2))
		Eventually(func() []string { return publisher.lastDeviceNames(nodeName) }).
			Should(ContainElement(utils.PciAddressToDeviceName(pf2)))

		cancel()
		Eventually(done).Should(BeClosed())
	})
})
