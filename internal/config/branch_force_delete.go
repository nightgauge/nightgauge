package config

import (
	yaml "gopkg.in/yaml.v3"
)

// MachineAllowsBranchForceDelete reports whether the machine-tier config file
// sets hooks.allow_branch_force_delete to true (#4284).
//
// It reads the machine file alone, never the merged config, for two reasons:
//
//   - the switch must apply in every repository on the machine, and Load
//     ignores the machine tier in a directory with no .nightgauge/config.yaml;
//   - it loosens a safety gate, so a committed project file or a local file
//     must not be able to turn it on for the operator (the same rule as
//     workspace.trusted_roots, #3495).
//
// The value decodes like every other boolean in the file. It fails closed: a
// missing or unreadable file, a YAML error, or a value that does not decode as
// a boolean (a quoted "true", a number) leaves forced branch deletion blocked.
func MachineAllowsBranchForceDelete() bool {
	data, err := readMachineConfigBytes()
	if err != nil {
		return false
	}
	var doc struct {
		Hooks struct {
			AllowBranchForceDelete bool `yaml:"allow_branch_force_delete"`
		} `yaml:"hooks"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return false
	}
	return doc.Hooks.AllowBranchForceDelete
}
