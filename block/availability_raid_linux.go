// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

// checkRaidMap handles only degraded raid/mirror targets. Healthy arrays retain
// the ordinary all-slaves traversal, including transport and nested-map checks.
func (c *AvailabilityChecker) checkRaidMap(path string, id devicemapper.DeviceID, targets []devicemapper.Target, slaves []os.DirEntry, walk *availabilityWalk) (bool, error) {
	degraded := false
	raid := false

	for _, target := range targets {
		// dm-raid1's choose_mirror excludes failed legs, but do_write maps every leg.
		if target.Type != "raid" && (target.Type != "mirror" || !walk.readOnly) {
			return false, nil
		}

		states, err := raidStates(target)
		if err != nil {
			return true, fmt.Errorf("invalid %s status for %s: %w", target.Type, path, err)
		}

		if target.Type == "mirror" && !strings.ContainsRune(states, 'A') {
			return true, fmt.Errorf("mirror %s has no readable legs: %w", path, ErrDeviceUnavailable)
		}

		degraded = degraded || strings.ContainsRune(states, 'D')
		raid = raid || target.Type == "raid"
	}

	if !degraded {
		return false, nil
	}

	var tables []devicemapper.Target

	if raid {
		if provider, ok := c.status.(interface {
			Table(devicemapper.DeviceID) ([]devicemapper.Target, error)
		}); ok {
			var err error

			tables, err = provider.Table(id)
			if err != nil {
				return true, fmt.Errorf("device-mapper table %s: %w", id, err)
			}
		} else {
			return false, nil
		}

		if len(tables) != len(targets) {
			return true, fmt.Errorf("raid table/status target mismatch for %s", path)
		}
	}

	return true, c.checkRaidLegs(path, targets, tables, slaves, walk)
}

func raidStates(target devicemapper.Target) (string, error) {
	fields := strings.Fields(target.Params)

	var (
		states, allowed string
		count           int
		err             error
	)

	switch target.Type {
	case "raid":
		if len(fields) != 8 {
			return "", fmt.Errorf("invalid raid INFO fields")
		}

		count, err = raidCount(fields[1])
		states, allowed = fields[2], "DAa-"
	case "mirror":
		if len(fields) < 6 {
			return "", fmt.Errorf("invalid mirror INFO fields")
		}

		count, err = raidCount(fields[0])
		if err == nil && len(fields) >= count+5 && fields[count+2] == "1" {
			states, allowed = fields[count+3], "AUDFSR"
		}
	}

	if err != nil || len(states) != count || count == 0 {
		return "", fmt.Errorf("invalid leg count or states")
	}

	for _, state := range states {
		if !strings.ContainsRune(allowed, state) {
			return "", fmt.Errorf("invalid leg state %q", state)
		}
	}

	return states, nil
}

func (c *AvailabilityChecker) checkRaidLegs(path string, targets, tables []devicemapper.Target, slaves []os.DirEntry, walk *availabilityWalk) error {
	failed := make(map[uint64]bool)
	active := make(map[uint64]bool)

	for i, target := range targets {
		if len(tables) != 0 && (target.Type != tables[i].Type || target.SectorStart != tables[i].SectorStart || target.Length != tables[i].Length) {
			return fmt.Errorf("raid table/status region mismatch for %s", path)
		}

		regionActive := make(map[uint64]bool)

		var err error

		if target.Type == "raid" {
			err = classifyRaidLegs(target.Params, tables[i].Params, failed, regionActive)
		} else {
			err = classifyMirrorLegs(target.Params, failed, regionActive)
		}

		if err != nil {
			return fmt.Errorf("raid identity for %s: %w", path, err)
		}

		if len(regionActive) == 0 {
			return fmt.Errorf("raid target at sector %d of %s has no viable legs: %w", target.SectorStart, path, ErrDeviceUnavailable)
		}

		for dev := range regionActive {
			active[dev] = true
		}
	}

	for dev := range failed {
		if active[dev] {
			return fmt.Errorf("raid %s reuses a failed leg in an active slot", path)
		}
	}

	seen := make(map[uint64]bool, len(slaves))

	for _, slave := range slaves {
		child, err := readDev(filepath.Join(path, "slaves", slave.Name()))
		if err != nil {
			return err
		}

		seen[child] = true
		if !active[child] && !failed[child] {
			return fmt.Errorf("unclassified raid dependency %s in %s", slave.Name(), path)
		}

		if err := c.check(child, walk, failed[child]); err != nil {
			return err
		}
	}

	return checkRaidMembers(path, failed, active, seen)
}

func checkRaidMembers(path string, failed, active, seen map[uint64]bool) error {
	for child := range failed {
		if !seen[child] {
			return fmt.Errorf("raid failed leg absent from slaves of %s", path)
		}
	}

	for child := range active {
		if !seen[child] {
			return fmt.Errorf("raid active leg absent from slaves of %s", path)
		}
	}

	return nil
}

func raidCount(raw string) (int, error) {
	count, err := strconv.Atoi(raw)
	if err != nil || count < 1 || count > maxAvailabilityNodes {
		return 0, fmt.Errorf("invalid leg count %q", raw)
	}

	return count, nil
}

func classifyLeg(raw string, state rune, failed, active map[uint64]bool) error {
	if raw == "-" {
		if state == '-' {
			return nil
		}

		return fmt.Errorf("missing device in occupied slot")
	}

	if state == '-' {
		return fmt.Errorf("device in empty slot")
	}

	dev, err := parseDev(raw)
	if err != nil {
		return err
	}

	if state == 'D' {
		failed[dev] = true
	} else {
		active[dev] = true
	}

	return nil
}

func classifyRaidLegs(info, table string, failed, active map[uint64]bool) error {
	status := strings.Fields(info)
	fields := strings.Fields(table)

	count, err := raidCount(status[1])
	if err != nil || len(fields) < 3 || fields[0] != status[0] {
		return fmt.Errorf("raid type or slot count mismatch")
	}

	params, err := strconv.Atoi(fields[1])
	if err != nil || params < 1 || params > len(fields)-3 {
		return fmt.Errorf("invalid raid parameter count")
	}

	end := 2 + params
	if len(fields) != end+1+2*count || fields[end] != status[1] {
		return fmt.Errorf("invalid raid metadata/data pairs")
	}

	for i, state := range status[2] {
		meta := fields[end+1+2*i]
		if meta != "-" {
			if err := classifyLeg(meta, state, failed, active); err != nil {
				return err
			}
		}

		if err := classifyLeg(fields[end+2+2*i], state, failed, active); err != nil {
			return err
		}
	}

	return nil
}

func classifyMirrorLegs(info string, failed, active map[uint64]bool) error {
	fields := strings.Fields(info)

	count, err := raidCount(fields[0])
	if err != nil {
		return err
	}

	for i, state := range fields[count+3] {
		if err := classifyLeg(fields[1+i], state, failed, active); err != nil {
			return err
		}
	}

	return nil
}
