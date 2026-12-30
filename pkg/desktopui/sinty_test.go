/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopui

import (
	"testing"
)

func TestSintyDesktopUsesItsOwnAdapter(t *testing.T) {
	directory := t.TempDir()
	withoutEmbeddedAdapters(t)
	writeTestAdapter(t, directory, BackendSinty)
	t.Setenv("CPAK_UI_ADAPTER_DIR", directory)
	t.Setenv("CPAK_UI_ADAPTER", "")
	t.Setenv("XDG_CURRENT_DESKTOP", "Singularity:wlroots")
	if backend := SelectBackend(BackendAuto); backend != BackendSinty {
		t.Fatalf("unexpected backend: %s", backend)
	}
}

func TestSintyDesktopWithoutAdapterUsesBuiltin(t *testing.T) {
	withoutEmbeddedAdapters(t)
	t.Setenv("CPAK_UI_ADAPTER_DIR", t.TempDir())
	t.Setenv("XDG_CURRENT_DESKTOP", "Singularity:wlroots")
	if backend := SelectBackend(BackendAuto); backend != BackendBuiltin {
		t.Fatalf("unexpected backend: %s", backend)
	}
}
