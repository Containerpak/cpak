/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package cpak

import (
	"testing"

	"github.com/mirkobrombin/cpak/pkg/types"
)

func TestHostThemesFollowGraphicalAccess(t *testing.T) {
	if hostThemesShared(types.Application{}, types.Override{}) {
		t.Fatal("a container without a display received the host themes")
	}
	if !hostThemesShared(types.Application{}, types.Override{SocketWayland: true}) {
		t.Fatal("a Wayland application did not receive the host themes")
	}
	if !hostThemesShared(types.Application{Flatpak: &types.FlatpakSource{}}, types.Override{}) {
		t.Fatal("a Flatpak application did not receive the host themes")
	}
}

func TestHostThemeEnvironmentAppendsAfterContainerData(t *testing.T) {
	environment := hostThemeEnvironment([]string{"XDG_DATA_DIRS=/app/share:/usr/share"}, types.Application{}, types.Override{SocketWayland: true})
	want := "/app/share:/usr/share:" + hostUserThemesShare + ":" + hostThemesShare
	if got := environmentValue(environment, "XDG_DATA_DIRS"); got != want {
		t.Fatalf("XDG_DATA_DIRS = %q, want %q", got, want)
	}
	environment = hostThemeEnvironment([]string{"LANG=C"}, types.Application{}, types.Override{})
	if got := environmentValue(environment, "XDG_DATA_DIRS"); got != "" {
		t.Fatalf("a container without a display received XDG_DATA_DIRS = %q", got)
	}
}

func TestInheritHostAppearanceLeavesThemeToSettingsPortal(t *testing.T) {
	if got := environmentValue(inheritHostAppearance([]string{"LANG=C"}, true), "GTK_THEME"); got != "" {
		t.Fatalf("GTK_THEME forced to %q while the settings portal serves the theme", got)
	}
}

func TestHostIconsReachNativeApplications(t *testing.T) {
	targets := map[string]bool{}
	for _, directory := range hostThemeDirectories(types.Application{}) {
		targets[directory[1]] = true
	}
	if !targets[hostThemesShare+"/icons"] || !targets[hostThemesShare+"/themes"] {
		t.Fatalf("native applications miss host themes or icons: %v", targets)
	}
	for _, directory := range hostThemeDirectories(types.Application{Flatpak: &types.FlatpakSource{}}) {
		if directory[1] == hostThemesShare+"/icons" {
			t.Fatal("Flatpak icons were shared outside the flatpak_host_icons option")
		}
	}
}
