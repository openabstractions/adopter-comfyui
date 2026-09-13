//go:build windows

package main

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// readRegisteredPrograms reads this account's uninstall registry entries
// whose DisplayName holds name: each one's InstallLocation and DisplayIcon.
// A key this account cannot read is skipped; a failed enumeration is the
// error, beside the entries read before it.
func readRegisteredPrograms() ([]registeredProgram, error) {
	const uninstall = `Software\Microsoft\Windows\CurrentVersion\Uninstall`
	parent, err := registry.OpenKey(registry.CURRENT_USER, uninstall, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := parent.ReadSubKeyNames(-1)
	parent.Close()
	var out []registeredProgram
	for _, name := range names {
		key, openErr := registry.OpenKey(registry.CURRENT_USER, uninstall+`\`+name, registry.QUERY_VALUE)
		if openErr != nil {
			continue
		}
		var entry registeredProgram
		entry.DisplayName, _, _ = key.GetStringValue("DisplayName")
		entry.InstallLocation, _, _ = key.GetStringValue("InstallLocation")
		entry.DisplayIcon, _, _ = key.GetStringValue("DisplayIcon")
		key.Close()
		out = append(out, entry)
	}
	return out, err
}
