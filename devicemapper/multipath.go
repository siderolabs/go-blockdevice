// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package devicemapper

import (
	"fmt"
	"strconv"
	"strings"
)

// MultipathPath describes a path in a multipath INFO status response.
type MultipathPath struct {
	Device string
	Active bool
}

// MultipathStatusPaths extracts all paths from a multipath target's INFO status
// parameters (Control.Status), not its table. Group state is independent of
// each path's A/F state.
func MultipathStatusPaths(params string) ([]MultipathPath, error) {
	if len(params) > maxListBufferSize {
		return nil, fmt.Errorf("multipath status exceeds %d bytes", maxListBufferSize)
	}

	p := multipathStatusParser{fields: strings.Fields(params)}

	features, err := p.count(2)
	if err != nil {
		return nil, err
	}

	if features != 2 {
		return nil, fmt.Errorf("multipath INFO feature count %d, want 2", features)
	}

	if _, err = p.count(1); err != nil {
		return nil, err
	}

	if err = p.unsigned(); err != nil {
		return nil, err
	}

	// INFO always emits zero handler arguments, even if a handler is configured.
	if _, err = p.count(0); err != nil {
		return nil, err
	}

	groups, err := p.count(1024)
	if err != nil {
		return nil, err
	}

	initial, err := p.count(1024)
	if err != nil {
		return nil, err
	}

	if (groups == 0 && initial != 0) || (groups > 0 && (initial == 0 || initial > groups)) {
		return nil, fmt.Errorf("invalid multipath initial group %d for %d groups", initial, groups)
	}

	var result []MultipathPath

	for group := range groups {
		paths, err := p.group(group)
		if err != nil {
			return nil, err
		}

		result = append(result, paths...)
	}

	if p.index != len(p.fields) {
		return nil, fmt.Errorf("unexpected trailing multipath status field %q", p.fields[p.index])
	}

	return result, nil
}

// MultipathActivePaths returns active devices from the same INFO status parser.
func MultipathActivePaths(params string) ([]string, error) {
	paths, err := MultipathStatusPaths(params)
	if err != nil {
		return nil, err
	}

	var active []string

	for _, path := range paths {
		if path.Active {
			active = append(active, path.Device)
		}
	}

	return active, nil
}

func decimalDeviceNumber(value string) bool {
	if value == "" {
		return false
	}

	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return false
		}
	}

	_, err := strconv.ParseUint(value, 10, 32)

	return err == nil
}

type multipathStatusParser struct {
	fields []string
	index  int
}

func (p *multipathStatusParser) group(group int) ([]MultipathPath, error) {
	state, err := p.next()
	if err != nil {
		return nil, err
	}

	if state != "A" && state != "D" && state != "E" {
		return nil, fmt.Errorf("invalid multipath group state %q", state)
	}

	if err = p.skipCounted(); err != nil {
		return nil, err
	}

	paths, err := p.count(1024)
	if err != nil {
		return nil, err
	}

	if paths == 0 {
		return nil, fmt.Errorf("multipath group %d has no paths", group)
	}

	selectorArgs, err := p.count(1024)
	if err != nil {
		return nil, err
	}

	var result []MultipathPath

	for range paths {
		path, pathErr := p.path(selectorArgs)
		if pathErr != nil {
			return nil, pathErr
		}

		result = append(result, path)
	}

	return result, nil
}

func (p *multipathStatusParser) path(selectorArgs int) (MultipathPath, error) {
	device, err := p.next()
	if err != nil {
		return MultipathPath{}, err
	}

	major, minor, ok := strings.Cut(device, ":")
	if !ok || !decimalDeviceNumber(major) || !decimalDeviceNumber(minor) {
		return MultipathPath{}, fmt.Errorf("invalid multipath path device %q", device)
	}

	state, err := p.next()
	if err != nil {
		return MultipathPath{}, err
	}

	if state != "A" && state != "F" {
		return MultipathPath{}, fmt.Errorf("invalid multipath path state %q", state)
	}

	if err = p.unsigned(); err != nil {
		return MultipathPath{}, err
	}

	if err = p.skip(selectorArgs); err != nil {
		return MultipathPath{}, err
	}

	return MultipathPath{Device: device, Active: state == "A"}, nil
}

func (p *multipathStatusParser) next() (string, error) {
	if p.index == len(p.fields) {
		return "", fmt.Errorf("truncated multipath status at field %d", p.index)
	}

	value := p.fields[p.index]
	p.index++

	return value, nil
}

func (p *multipathStatusParser) count(limit int) (int, error) {
	value, err := p.next()
	if err != nil {
		return 0, err
	}

	parsed, err := strconv.ParseUint(value, 10, 32)
	if !decimalDeviceNumber(value) || err != nil || parsed > uint64(limit) {
		return 0, fmt.Errorf("invalid multipath count %q (limit %d)", value, limit)
	}

	return int(parsed), nil
}

func (p *multipathStatusParser) unsigned() error {
	value, err := p.next()
	if err != nil {
		return err
	}

	if !decimalDeviceNumber(value) {
		return fmt.Errorf("invalid multipath numeric field %q", value)
	}

	return nil
}

func (p *multipathStatusParser) skipCounted() error {
	count, err := p.count(1024)
	if err != nil {
		return err
	}

	return p.skip(count)
}

func (p *multipathStatusParser) skip(count int) error {
	if count > len(p.fields)-p.index {
		return fmt.Errorf("truncated multipath status at field %d: need %d more fields", p.index, count)
	}

	p.index += count

	return nil
}
