// Package version holds the release identity of the orchestrator and the
// compatibility window every server component honours: the CURRENT release
// and the PREVIOUS one ("n-1"). This lets components be upgraded one at a
// time (and sites one at a time), and lets any of them be rolled back to the
// previous stable release, without a big-bang upgrade.
//
// Four things are versioned independently, each as a small integer that
// increases by at most one per release:
//
//	Config    format of configuration files and documents: job definitions,
//	          the price catalog, deploy targets, the SYNMON_CONFIG_VERSION of
//	          service and worker environments. Documents carry "configVersion".
//	Protocol  the worker <-> liaison wire protocol (sent on every poll).
//	Schema    the persisted data layout in the store. Changes are expand-only
//	          within the window, so release n-1 can read what n writes.
//	Release   the human-facing semantic version (major.minor.patch); "n-1"
//	          means the previous minor release.
//
// Rule for contributors: a release may only ADD optional fields to configs,
// wire messages and stored data, and must keep accepting the previous
// version (upgrading it on read, see Upgrade*). Removing or renaming happens
// one release later, once nothing on n-1 is left (see docs/VERSIONING.md).
package version

import (
	"fmt"
	"strconv"
	"strings"
)

// Current versions of this build. Variables (not constants) so tests can
// simulate other releases.
var (
	Release  = "0.3.0"
	Config   = 2
	Protocol = 2
	Schema   = 3
)

// Min* are the oldest versions this build still accepts (current - 1).
func MinConfig() int   { return Config - 1 }
func MinProtocol() int { return Protocol - 1 }
func MinSchema() int   { return Schema - 1 }

// Info describes this build (served by GET /v1/versions and `synmon version`).
type Info struct {
	Release     string `json:"release"`
	Config      int    `json:"configVersion"`
	MinConfig   int    `json:"minConfigVersion"`
	Protocol    int    `json:"protocolVersion"`
	MinProtocol int    `json:"minProtocolVersion"`
	Schema      int    `json:"schemaVersion"`
	MinSchema   int    `json:"minSchemaVersion"`
	Supports    string `json:"supportsReleases"` // e.g. "0.1.x - 0.2.x"
}

// Current returns this build's Info.
func Current() Info {
	maj, min, _ := parse(Release)
	prev := fmt.Sprintf("%d.%d.x", maj, min-1)
	if min == 0 {
		prev = fmt.Sprintf("%d.x (last minor)", maj-1)
	}
	return Info{Release: Release, Config: Config, MinConfig: MinConfig(), Protocol: Protocol, MinProtocol: MinProtocol(),
		Schema: Schema, MinSchema: MinSchema(), Supports: fmt.Sprintf("%s - %d.%d.x", prev, maj, min)}
}

func parse(r string) (maj, min, patch int) {
	p := strings.SplitN(strings.TrimPrefix(strings.SplitN(r, "-", 2)[0], "v"), ".", 3)
	if len(p) > 0 {
		maj, _ = strconv.Atoi(p[0])
	}
	if len(p) > 1 {
		min, _ = strconv.Atoi(p[1])
	}
	if len(p) > 2 {
		patch, _ = strconv.Atoi(p[2])
	}
	return
}

// Compat classifies another component's release relative to this one.
type Compat string

const (
	Same        Compat = "current"     // same minor release
	Previous    Compat = "n-1"         // previous minor: supported, upgrade when convenient
	Next        Compat = "n+1"         // one minor newer (this component is the n-1 one): supported
	Unsupported Compat = "unsupported" // outside the window
	Unknown     Compat = "unknown"     // no version reported (pre-0.2 components)
)

// CompareRelease tells where release r stands relative to this build.
func CompareRelease(r string) Compat {
	if strings.TrimSpace(r) == "" {
		return Unknown
	}
	m1, n1, _ := parse(Release)
	m2, n2, _ := parse(r)
	a, b := m1*1000+n1, m2*1000+n2
	switch {
	case a == b:
		return Same
	case b == a-1, m2 == m1-1 && n1 == 0: // previous minor, or last minor of the previous major
		return Previous
	case b == a+1: // a major jump is never assumed compatible
		return Next
	}
	return Unsupported
}

// CheckConfig validates the configVersion of a document of the given kind.
// 0 (field missing) means a document from before versioning, i.e. version 1.
// It returns the effective version.
func CheckConfig(kind string, v int) (int, error) {
	if v == 0 {
		v = 1
	}
	switch {
	case v > Config:
		return v, fmt.Errorf("%s configVersion %d was written by a newer release; this component (release %s) understands %d and %d: upgrade it, or write version %d",
			kind, v, Release, MinConfig(), Config, Config)
	case v < MinConfig():
		return v, fmt.Errorf("%s configVersion %d is no longer supported by release %s (supported: %d and %d); convert it with the previous release first",
			kind, v, Release, MinConfig(), Config)
	}
	return v, nil
}

// CheckProtocol validates a worker's protocol version (0 = before versioning = 1).
func CheckProtocol(v int) (int, error) {
	if v == 0 {
		v = 1
	}
	if v < MinProtocol() {
		return v, fmt.Errorf("worker protocol %d is too old: release %s accepts protocol %d and %d; upgrade the monitoring-center image", v, Release, MinProtocol(), Protocol)
	}
	return v, nil
}

// Negotiate returns the protocol both sides speak: the lower of the two.
// A worker newer than the orchestrator (orchestrator rolled back) talks the
// orchestrator's protocol; an older worker keeps its own.
func Negotiate(worker int) int {
	if worker == 0 {
		worker = 1
	}
	if worker < Protocol {
		return worker
	}
	return Protocol
}

// CheckSchema decides whether this build may run against a store whose
// recorded schema is stored. It may: when equal; when one older (this build
// upgrades it, expand-only); when one newer (this build is the n-1 release
// being run during a rolling upgrade or after a rollback).
func CheckSchema(stored int) (upgrade bool, err error) {
	switch {
	case stored == Schema:
		return false, nil
	case stored == Schema-1:
		return true, nil
	case stored == Schema+1:
		return false, nil
	case stored > Schema+1:
		return false, fmt.Errorf("store schema %d is more than one release ahead of this build (schema %d, release %s): roll forward to a newer release", stored, Schema, Release)
	}
	return false, fmt.Errorf("store schema %d is more than one release behind this build (schema %d, release %s): upgrade through the intermediate release first", stored, Schema, Release)
}
