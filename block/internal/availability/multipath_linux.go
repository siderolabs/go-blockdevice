// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package availability

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

func (c *Checker) checkMultipath(path string, targets []devicemapper.Target, slaves []os.DirEntry, walk *traversal) error {
	members, dangling, err := c.multipathMembers(path, slaves, walk)
	if err != nil {
		return err
	}

	paths := make([][]uint64, 0, len(targets))
	for _, target := range targets {
		region, err := c.multipathRegion(path, target, members, dangling)
		if err != nil {
			return err
		}

		paths = append(paths, region)
	}

	for i, region := range paths {
		usable := false

		for _, dev := range region {
			err := c.check(dev, walk, false)
			if err == nil {
				usable = true
			} else if !errors.Is(err, ErrDeviceUnavailable) && !c.pathDeleted(dev, err) {
				return err
			}
		}

		if !usable {
			return fmt.Errorf("multipath target at sector %d of %s has no usable paths: %w", targets[i].SectorStart, path, ErrDeviceUnavailable)
		}
	}

	return nil
}

func (c *Checker) multipathMembers(path string, slaves []os.DirEntry, walk *traversal) (map[uint64]bool, bool, error) {
	members := make(map[uint64]bool, len(slaves))
	dangling := false

	for _, slave := range slaves {
		dev, gone, err := readSlave(path, slave.Name())
		if gone {
			dangling = true

			continue
		}

		if err != nil {
			return nil, false, err
		}

		members[dev] = true
		// Failed paths need no transport check, but no DRBD dependency may
		// hide behind an inactive route.
		if err := c.check(dev, walk, true); err != nil && !c.pathDeleted(dev, err) {
			return nil, false, err
		}
	}

	return members, dangling, nil
}

func (c *Checker) multipathRegion(path string, target devicemapper.Target, members map[uint64]bool, dangling bool) ([]uint64, error) {
	if target.Type != "multipath" {
		return nil, fmt.Errorf("unexpected target %q for %s", target.Type, path)
	}

	statusPaths, err := devicemapper.MultipathStatusPaths(target.Params)
	if err != nil {
		return nil, fmt.Errorf("multipath status %s: %w", path, err)
	}

	var region []uint64

	for _, statusPath := range statusPaths {
		dev, err := parseDev(statusPath.Device)
		if err != nil {
			return nil, err
		}

		// Check status numbers even for failed paths with no sysfs entry.
		if unix.Major(dev) == DRBDMajor {
			return nil, fmt.Errorf("DRBD device %s: %w", statusPath.Device, ErrDeviceUnavailable)
		}

		if !statusPath.Active {
			continue
		}

		if !members[dev] {
			if dangling && c.devMissing(dev) {
				continue
			}

			return nil, fmt.Errorf("multipath active path %s not in slaves of %s", statusPath.Device, path)
		}

		region = append(region, dev)
	}

	return region, nil
}
