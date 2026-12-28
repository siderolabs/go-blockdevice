// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package availability

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MD leaves some states without intervention, so those are read again; a lasting veto remains bounded.
const (
	mdRetries    = 4
	mdRetryDelay = 10 * time.Millisecond
)

// checkMDState reports whether the device is an MD array, and fails if the array is not serving.
func checkMDState(path string, readOnly bool) (bool, error) {
	if md, err := exists(path, "md"); !md || err != nil {
		return false, err
	}

	for retries := mdRetries; ; retries-- {
		state, err := readAttr(path, "md", "array_state")
		if err != nil {
			return false, err
		}

		switch state {
		case "readonly", "read-auto", "clean", "active", "active-idle":
			return true, nil
		case "write-pending":
			// Reads of the parity levels go through the stripe cache, which waits for the superblock update.
			if readOnly {
				level, err := readAttr(path, "md", "level")
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return false, err
				}

				if level == "raid1" || level == "raid10" {
					return true, nil
				}
			}

			if retries > 0 {
				time.Sleep(mdRetryDelay)

				continue
			}
		}

		return false, fmt.Errorf("non-serving MD array %s: %w", path, ErrDeviceUnavailable)
	}
}

type mdMember struct {
	slot string
	// out is set for a member the array does not use, inSync for one which holds valid data.
	out, inSync, journal bool
}

func readMDMember(path, name string, readOnly bool) (mdMember, error) {
	for retries := mdRetries; ; retries-- {
		state, err := readAttr(path, "md", "dev-"+name, "state")
		if err != nil {
			return mdMember{}, err
		}

		flags := strings.Split(state, ",")
		faulty := slices.Contains(flags, "faulty")

		member := mdMember{
			inSync:  slices.Contains(flags, "in_sync"),
			journal: slices.Contains(flags, "journal"),
		}

		member.slot, err = readAttr(path, "md", "dev-"+name, "slot")
		if err != nil && (faulty || slices.Contains(flags, "spare") || !errors.Is(err, os.ErrNotExist)) {
			return mdMember{}, err
		}

		// A failed member may still occupy an active slot until MD evicts it.
		if member.slot == "none" && (faulty || slices.Contains(flags, "spare")) || member.slot == "journal" && faulty {
			member.out = true

			return member, nil
		}

		if !slices.Contains(flags, "blocked") {
			return member, nil
		}

		// A blocked member can also be shown as faulty, either until its bad blocks are
		// acknowledged, or until the superblock update which evicts it.
		if retries > 0 {
			time.Sleep(mdRetryDelay)

			continue
		}

		// Only writes wait for a blocked member.
		if readOnly {
			return member, nil
		}

		return mdMember{}, fmt.Errorf("MD member %s blocked: %w", name, ErrDeviceUnavailable)
	}
}

// checkMDRedundancy fails if the array has lost more members than its level tolerates.
func checkMDRedundancy(path string, members []mdMember) error {
	if !slices.ContainsFunc(members, func(member mdMember) bool { return !member.out && !member.journal }) {
		return fmt.Errorf("MD array %s has no usable members: %w", path, ErrDeviceUnavailable)
	}

	level, err := readAttr(path, "md", "level")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	enough := true

	switch level {
	case "raid4", "raid5", "raid6":
		enough, err = mdParityEnough(path, level)
	case "raid10":
		enough, err = mdRaid10Enough(path, members)
	}

	if err != nil {
		return fmt.Errorf("MD redundancy of %s: %w", path, err)
	}

	if !enough {
		return fmt.Errorf("MD array %s has too many failed members: %w", path, ErrDeviceUnavailable)
	}

	return nil
}

func mdParityEnough(path, level string) (bool, error) {
	raw, err := readAttr(path, "md", "degraded")
	if err != nil {
		return false, err
	}

	degraded, err := strconv.Atoi(raw)
	if err != nil {
		return false, err
	}

	return degraded <= parityLegs(level), nil
}

func mdRaid10Enough(path string, members []mdMember) (bool, error) {
	rawDisks, err := readAttr(path, "md", "raid_disks")
	if err != nil {
		return false, err
	}

	rawLayout, err := readAttr(path, "md", "layout")
	if err != nil {
		return false, err
	}

	if strings.Contains(rawDisks+rawLayout, "(") {
		return true, nil
	}

	disks, err := raidCount(rawDisks)
	if err != nil {
		return false, err
	}

	layout, err := strconv.ParseUint(rawLayout, 10, 32)
	if err != nil {
		return false, err
	}

	alive := make([]bool, disks)

	for _, member := range members {
		// Members without a slot are spares.
		if slot, err := strconv.Atoi(member.slot); err == nil && slot >= 0 && slot < disks && member.inSync {
			alive[slot] = true
		}
	}

	near, far := int(layout&0xff), int(layout>>8&0xff)

	return raid10Enough(alive, near, near*far), nil
}
