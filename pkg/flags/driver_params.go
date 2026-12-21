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

package flags

import (
	"time"

	cli "github.com/urfave/cli/v2"
)

// DefaultDiscoveryInterval is how often devices are rediscovered to detect hardware changes (e.g. VF creation).
const DefaultDiscoveryInterval = 30 * time.Second

const discoveryConfigCategory = "Discovery config:"

type DiscoveryConfig struct {
	TopologyFilepath       string
	DisableVirtualFunction bool
	// DiscoveryInterval is the period of device rediscovery. Zero or negative disables rediscovery.
	DiscoveryInterval time.Duration
}

func (c *DiscoveryConfig) Flags() []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{
			Category:    discoveryConfigCategory,
			Name:        "topology-file",
			Usage:       "File location of device topology.",
			Destination: &c.TopologyFilepath,
			EnvVars:     []string{"TOPOLOGY_FILE"},
		},
		&cli.BoolFlag{
			Category:    discoveryConfigCategory,
			Name:        "disable-virtual-function",
			Usage:       "Never report VF support, even if VF devices are discovered on the node.",
			Destination: &c.DisableVirtualFunction,
			EnvVars:     []string{"DISABLE_VIRTUAL_FUNCTION"},
		},
		&cli.DurationFlag{
			Category:    discoveryConfigCategory,
			Name:        "discovery-interval",
			Usage:       "Interval to rediscover devices and republish the ResourceSlice when they change. Zero disables rediscovery.",
			Value:       DefaultDiscoveryInterval,
			Destination: &c.DiscoveryInterval,
			EnvVars:     []string{"DISCOVERY_INTERVAL"},
		},
	}
	return flags
}
