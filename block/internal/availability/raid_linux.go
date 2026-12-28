// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package availability

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

// checkRaidMap handles only degraded raid/mirror targets. Healthy arrays retain
// the ordinary all-slaves traversal, including transport and nested-map checks.
func (c *Checker) checkRaidMap(path string, id devicemapper.DeviceID, targets []devicemapper.Target, slaves []os.DirEntry, walk *traversal) (bool, error) {
	degraded := false
	raid := false

	for _, target := range targets {
		// dm-raid1's choose_mirror excludes failed legs, but do_write maps every leg.
		if target.Type != "raid" && (target.Type != "mirror" || !walk.readOnly) {
			return false, nil
		}

		states, logState, err := raidStates(target)
		if err != nil {
			return true, fmt.Errorf("invalid %s status for %s: %w", target.Type, path, err)
		}

		if target.Type == "mirror" && !strings.ContainsRune(states, 'A') {
			return true, fmt.Errorf("mirror %s has no readable legs: %w", path, ErrDeviceUnavailable)
		}

		degraded = degraded || strings.ContainsRune(states+logState, 'D')
		raid = raid || target.Type == "raid"
	}

	if !degraded {
		return false, nil
	}

	var tables []devicemapper.Target

	if raid {
		provider, ok := c.status.(mapTable)
		if !ok {
			return false, nil
		}

		var err error

		if tables, err = provider.Table(id); err != nil {
			return true, fmt.Errorf("device-mapper table %s: %w", id, err)
		}

		if len(tables) != len(targets) {
			return true, fmt.Errorf("raid table/status target mismatch for %s", path)
		}
	}

	return true, c.checkRaidLegs(path, targets, tables, slaves, walk)
}

// raidStates returns one state per leg, and the state of the journal or log device
// ("-" if there is none). Every state of a mirror other than 'A' is reported as 'D',
// as choose_mirror skips any leg with a non-zero error count.
func raidStates(target devicemapper.Target) (states, logState string, err error) {
	fields := strings.Fields(target.Params)

	var allowed string

	switch target.Type {
	case "raid":
		if len(fields) != 8 {
			return "", "", fmt.Errorf("invalid raid INFO fields")
		}

		// The count is not the number of states while reshaping to fewer disks.
		if _, err = raidCount(fields[1]); err != nil {
			return "", "", err
		}

		states, logState, allowed = fields[2], fields[7], "DAa-"
	case "mirror":
		if len(fields) < 6 {
			return "", "", fmt.Errorf("invalid mirror INFO fields")
		}

		count, err := raidCount(fields[0])
		if err != nil {
			return "", "", err
		}

		if len(fields) < count+5 || fields[count+2] != "1" || len(fields[count+3]) != count {
			return "", "", fmt.Errorf("invalid leg count or states")
		}

		states, logState, allowed = fields[count+3], "-", "AUDFSR"

		if _, state, ok := mirrorLog(fields[count+4:]); ok {
			logState = state
		}
	}

	if !slices.Contains([]string{"D", "A", "a", "F", "-"}, logState) {
		return "", "", fmt.Errorf("invalid log state %q", logState)
	}

	for _, state := range states {
		if !strings.ContainsRune(allowed, state) {
			return "", "", fmt.Errorf("invalid leg state %q", state)
		}
	}

	if target.Type == "mirror" {
		states = strings.NewReplacer("U", "D", "F", "D", "S", "D", "R", "D").Replace(states)
		logState = strings.ReplaceAll(logState, "F", "D")
	}

	return states, logState, nil
}

// mirrorLog parses the log status of a mirror: "3 disk <dev> <state>", or "1 core" without a device.
func mirrorLog(fields []string) (dev, state string, ok bool) {
	if len(fields) != 4 || fields[0] != "3" {
		return "", "", false
	}

	return fields[2], fields[3], true
}

// classifyRaidDevices splits the legs and the log devices of all targets by their state. The
// kernel tracks errors for each target, so a device which failed in one target can still be
// active in another.
func classifyRaidDevices(path string, targets, tables []devicemapper.Target) (failed, active map[uint64]bool, err error) {
	failed = make(map[uint64]bool)
	active = make(map[uint64]bool)

	for i, target := range targets {
		if len(tables) != 0 && (target.Type != tables[i].Type || target.SectorStart != tables[i].SectorStart || target.Length != tables[i].Length) {
			return nil, nil, fmt.Errorf("raid table/status region mismatch for %s", path)
		}

		states, logState, err := raidStates(target)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid %s status for %s: %w", target.Type, path, err)
		}

		regionFailed, regionActive := make(map[uint64]bool), make(map[uint64]bool)

		var logDev string

		if target.Type == "raid" {
			logDev, err = classifyRaidLegs(states, tables[i].Params, regionFailed, regionActive)
		} else {
			logDev, err = classifyMirrorLegs(states, target.Params, regionFailed, regionActive)
		}

		if err != nil {
			return nil, nil, fmt.Errorf("raid identity for %s: %w", path, err)
		}

		if len(regionActive) == 0 {
			return nil, nil, fmt.Errorf("raid target at sector %d of %s has no viable legs: %w", target.SectorStart, path, ErrDeviceUnavailable)
		}

		if target.Type == "raid" && !raidEnough(states, tables[i].Params) {
			return nil, nil, fmt.Errorf("raid target at sector %d of %s has too many failed legs: %w", target.SectorStart, path, ErrDeviceUnavailable)
		}

		for dev := range regionFailed {
			if regionActive[dev] {
				return nil, nil, fmt.Errorf("raid %s reuses a failed leg in an active slot", path)
			}
		}

		maps.Copy(failed, regionFailed)
		maps.Copy(active, regionActive)

		// The log can't serve data, so it doesn't count as a viable leg above.
		if logDev != "" {
			if err := classifyLeg(logDev, rune(logState[0]), failed, active); err != nil {
				return nil, nil, fmt.Errorf("raid log identity for %s: %w", path, err)
			}
		}
	}

	for dev := range active {
		delete(failed, dev)
	}

	return failed, active, nil
}

func (c *Checker) checkRaidLegs(path string, targets, tables []devicemapper.Target, slaves []os.DirEntry, walk *traversal) error {
	failed, active, err := classifyRaidDevices(path, targets, tables)
	if err != nil {
		return err
	}

	dangling := false

	for _, slave := range slaves {
		child, gone, err := readSlave(path, slave.Name())
		if gone {
			// The link has no device number, so match it by elimination below.
			dangling = true

			continue
		}

		if err != nil {
			return err
		}

		if !active[child] && !failed[child] {
			return fmt.Errorf("unclassified raid dependency %s in %s", slave.Name(), path)
		}

		if err := c.check(child, walk, failed[child]); err != nil {
			return err
		}

		delete(active, child)
		delete(failed, child)
	}

	for dev := range failed {
		err := c.check(dev, walk, true)
		if dangling && c.pathDeleted(dev, err) {
			delete(failed, dev)
		} else if err != nil {
			return err
		}
	}

	for dev := range active {
		if dangling && c.devMissing(dev) {
			return fmt.Errorf("active raid leg %s of %s is removed: %w", formatDev(dev), path, ErrDeviceUnavailable)
		}
	}

	if len(active)+len(failed) != 0 {
		return fmt.Errorf("raid legs absent from slaves of %s", path)
	}

	return nil
}

// raidEnough reports whether the array still has all of its data. The table is already
// validated by classifyRaidLegs.
func raidEnough(states, table string) bool {
	fields := strings.Fields(table)

	alive := make([]bool, 0, len(states))
	lost := 0

	for _, state := range states {
		ok := state != 'D' && state != '-'
		if !ok {
			lost++
		}

		alive = append(alive, ok)
	}

	switch {
	case strings.HasPrefix(fields[0], "raid10"):
		// The kernel defaults, unless the table overrides them.
		near, copies := 2, 2

		if i := slices.Index(fields, "raid10_copies"); i >= 0 {
			if n, err := strconv.Atoi(fields[i+1]); err == nil {
				near, copies = n, n
			}
		}

		if i := slices.Index(fields, "raid10_format"); i >= 0 && fields[i+1] != "near" {
			near = 1
		}

		return raid10Enough(alive, near, copies)
	case fields[0] == "raid1":
		return lost < len(states)
	default:
		return lost <= parityLegs(fields[0])
	}
}

// parityLegs returns how many legs an array of a striped level can lose.
func parityLegs(level string) int {
	switch {
	case strings.HasPrefix(level, "raid6"):
		return 2
	case strings.HasPrefix(level, "raid4"), strings.HasPrefix(level, "raid5"):
		return 1
	default:
		return 0
	}
}

// raid10Enough mirrors _enough() of the kernel: every group of adjacent slots which holds
// the copies of a chunk needs a live one.
func raid10Enough(alive []bool, near, copies int) bool {
	if near < 1 || copies < 1 {
		return false
	}

	// The groups repeat after at most len(alive) steps.
	for group := range alive {
		found := false

		for i := range min(copies, len(alive)) {
			found = found || alive[(group*near+i)%len(alive)]
		}

		if !found {
			return false
		}
	}

	return true
}

func raidCount(raw string) (int, error) {
	count, err := strconv.Atoi(raw)
	if err != nil || count < 1 || count > maxNodes {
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

// classifyRaidLegs returns the journal device, if any. The raid type is not compared with
// the one in the status, as the kernel can report another name for the same layout.
func classifyRaidLegs(states, table string, failed, active map[uint64]bool) (string, error) {
	fields := strings.Fields(table)
	if len(fields) < 3 {
		return "", fmt.Errorf("invalid raid table fields")
	}

	params, err := strconv.Atoi(fields[1])
	if err != nil || params < 1 || params > len(fields)-3 {
		return "", fmt.Errorf("invalid raid parameter count")
	}

	end := 2 + params
	if len(fields) != end+1+2*len(states) || fields[end] != strconv.Itoa(len(states)) {
		return "", fmt.Errorf("invalid raid metadata/data pairs")
	}

	for i, state := range states {
		meta := fields[end+1+2*i]
		if meta != "-" {
			if err := classifyLeg(meta, state, failed, active); err != nil {
				return "", err
			}
		}

		if err := classifyLeg(fields[end+2+2*i], state, failed, active); err != nil {
			return "", err
		}
	}

	// The device follows its keyword; fields[end] is the slot count.
	if i := slices.Index(fields[2:end], "journal_dev"); i >= 0 {
		return fields[2+i+1], nil
	}

	return "", nil
}

// classifyMirrorLegs returns the log device, if any. The info is already validated by raidStates.
func classifyMirrorLegs(states, info string, failed, active map[uint64]bool) (string, error) {
	fields := strings.Fields(info)

	for i, state := range states {
		if err := classifyLeg(fields[1+i], state, failed, active); err != nil {
			return "", err
		}
	}

	logDev, _, _ := mirrorLog(fields[len(states)+4:])

	return logDev, nil
}
