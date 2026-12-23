/*
 * +-------------------------------------------------------------------+
 * | (C) Copyright IBM Corp. 2025, 2026                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */
package driver

import (
	"context"
	"time"

	"github.com/ibm-aiu/dra-driver-spyre/internal/state"
)

// Exported aliases of internal types and helpers, used by the unit tests under test/unit-test/driver.
type (
	Driver            = driver
	ResourcePublisher = resourcePublisher
)

// NewDriverWithPublisher creates a driver that publishes through the given publisher
// without starting the kubelet plugin, health check or rediscovery loop. For testing.
func NewDriverWithPublisher(deviceState *state.DeviceState, publisher ResourcePublisher, nodeName string) *Driver {
	return &driver{state: deviceState, helper: publisher, nodeName: nodeName}
}

// State returns the device state of the driver. For testing.
func (d *driver) State() *state.DeviceState {
	return d.state
}

// PublishResources publishes the current allocatable devices. For testing.
func (d *driver) PublishResources(ctx context.Context) error {
	return d.publishResources(ctx)
}

// Rediscover runs a single rediscovery pass. For testing.
func (d *driver) Rediscover(ctx context.Context) {
	d.rediscover(ctx)
}

// RediscoverLoop runs the periodic rediscovery until ctx is cancelled. For testing.
func (d *driver) RediscoverLoop(ctx context.Context, interval time.Duration) {
	d.rediscoverLoop(ctx, interval)
}
