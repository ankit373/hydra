// SPDX-License-Identifier: MIT

package mcpregistry

// SaveStates and SaveAliases put a whole file in place for a test.
func SaveStates(states map[string]ServerState) error { return writeFileJSON(statePath(), states) }

func SaveAliases(m map[string]aliasEntry) error { return writeFileJSON(aliasPath(), m) }
