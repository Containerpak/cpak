/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package cpak

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mirkobrombin/cpak/pkg/types"
)

const (
	hostThemesShare     = "/run/host/share"
	hostUserThemesShare = "/run/host/user-share"
)

func hostThemesShared(app types.Application, override types.Override) bool {
	return app.Flatpak != nil || override.SocketWayland || override.SocketX11
}

func hostThemeDirectories(app types.Application) [][2]string {
	kinds := []string{"themes"}
	if app.Flatpak == nil {
		kinds = append(kinds, "icons")
	}
	home, homeErr := os.UserHomeDir()
	directories := [][2]string{}
	for _, kind := range kinds {
		directories = append(directories, [2]string{filepath.Join("/usr/share", kind), filepath.Join(hostThemesShare, kind)})
		if homeErr == nil {
			directories = append(directories, [2]string{filepath.Join(home, ".local", "share", kind), filepath.Join(hostUserThemesShare, kind)})
		}
	}
	return directories
}

func (c *Cpak) hostThemeArguments(app types.Application, override types.Override) ([]string, error) {
	if !hostThemesShared(app, override) {
		return nil, nil
	}
	arguments := []string{}
	for _, directory := range hostThemeDirectories(app) {
		info, err := os.Stat(directory[0])
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			continue
		}
		resolved, err := filepath.EvalSymlinks(directory[0])
		if err != nil {
			return nil, err
		}
		for _, state := range c.cpakStateDirectories() {
			if canonical, err := filepath.EvalSymlinks(state); err == nil {
				state = canonical
			}
			if types.PathIsCpakState(resolved, []string{state}) || types.PathIsCpakState(state, []string{resolved}) {
				return nil, fmt.Errorf("host theme directory overlaps cpak state: %s", directory[0])
			}
		}
		arguments = append(arguments, "--extra-links", resolved+":"+directory[1])
	}
	return arguments, nil
}

func hostThemeEnvironment(environment []string, app types.Application, override types.Override) []string {
	if !hostThemesShared(app, override) {
		return environment
	}
	return appendEnvironmentPath(environment, "XDG_DATA_DIRS", hostUserThemesShare+":"+hostThemesShare, "/usr/local/share:/usr/share")
}

func appendEnvironmentPath(environment []string, name, entry, fallback string) []string {
	current := environmentValue(environment, name)
	if current == "" {
		current = fallback
	}
	seen := map[string]bool{}
	paths := []string{}
	for _, path := range strings.Split(current+":"+entry, ":") {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return setEnvironmentValue(environment, name, strings.Join(paths, ":"))
}
