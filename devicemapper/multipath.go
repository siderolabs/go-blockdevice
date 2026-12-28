// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package devicemapper

import (
	"fmt"
	"math"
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

	if features := p.number(2); features != 2 {
		p.failf("multipath INFO feature count %d, want 2", features)
	}

	p.number(1)              // queue_if_no_path state
	p.number(math.MaxUint32) // priority group init count
	p.number(0)              // INFO always emits zero handler arguments, even if a handler is configured

	groups := p.number(maxMultipathCount)
	initial := p.number(maxMultipathCount)

	if (groups == 0) != (initial == 0) || initial > groups {
		p.failf("invalid multipath initial group %d for %d groups", initial, groups)
	}

	var result []MultipathPath

	for range groups {
		result = append(result, p.group()...)
	}

	if len(p.fields) != 0 {
		p.failf("unexpected trailing multipath status field %q", p.fields[0])
	}

	if p.err != nil {
		return nil, p.err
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

const maxMultipathCount = 1024

// multipathStatusParser consumes fields left to right. The first error sticks,
// after which every read yields a zero value.
type multipathStatusParser struct {
	err    error
	fields []string
}

func (p *multipathStatusParser) failf(format string, args ...any) {
	if p.err == nil {
		p.err = fmt.Errorf(format, args...)
	}
}

func (p *multipathStatusParser) group() []MultipathPath {
	if state := p.next(); state != "A" && state != "D" && state != "E" {
		p.failf("invalid multipath group state %q", state)
	}

	p.skip(p.number(maxMultipathCount))

	paths := p.number(maxMultipathCount)
	if paths == 0 {
		p.failf("multipath group has no paths")
	}

	selectorArgs := p.number(maxMultipathCount)

	result := make([]MultipathPath, 0, paths)

	for range paths {
		result = append(result, p.path(selectorArgs))
	}

	return result
}

func (p *multipathStatusParser) path(selectorArgs int) MultipathPath {
	device := p.next()

	major, minor, _ := strings.Cut(device, ":")
	for _, number := range []string{major, minor} {
		if _, err := strconv.ParseUint(number, 10, 32); err != nil {
			p.failf("invalid multipath path device %q", device)
		}
	}

	state := p.next()
	if state != "A" && state != "F" {
		p.failf("invalid multipath path state %q", state)
	}

	p.number(math.MaxUint32) // fail count
	p.skip(selectorArgs)

	return MultipathPath{Device: device, Active: state == "A"}
}

func (p *multipathStatusParser) next() string {
	if len(p.fields) == 0 {
		p.failf("truncated multipath status")
	}

	if p.err != nil {
		return ""
	}

	value := p.fields[0]
	p.fields = p.fields[1:]

	return value
}

func (p *multipathStatusParser) number(limit uint64) int {
	value := p.next()

	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil || parsed > limit {
		p.failf("invalid multipath number %q (limit %d)", value, limit)

		return 0
	}

	return int(parsed)
}

func (p *multipathStatusParser) skip(count int) {
	if count > len(p.fields) {
		p.failf("truncated multipath status: need %d more fields", count)

		return
	}

	p.fields = p.fields[count:]
}
