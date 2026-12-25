/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package systemauthority

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func usePrefixes(t *testing.T, prefixes ...string) {
	t.Helper()
	original := installPrefixes
	installPrefixes = prefixes
	t.Cleanup(func() { installPrefixes = original })
}

func usePolkitDirectories(t *testing.T, directories ...string) {
	t.Helper()
	original := polkitActionsPaths
	polkitActionsPaths = directories
	t.Cleanup(func() { polkitActionsPaths = original })
}

func TestWritableLayoutSkipsUnusablePrefix(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, "blocked")
	fallback := filepath.Join(root, "fallback")
	if err := os.WriteFile(blocked, nil, 0644); err != nil {
		t.Fatal(err)
	}
	usePrefixes(t, blocked, fallback)
	usePolkitDirectories(t, filepath.Join(root, "actions"))
	target, err := writableLayout()
	if err != nil {
		t.Fatal(err)
	}
	if target.prefix != fallback {
		t.Fatalf("got prefix %s, want the usable one %s", target.prefix, fallback)
	}
	if _, err := os.Stat(filepath.Join(fallback, "bin")); err != nil {
		t.Fatalf("the chosen prefix was not prepared: %v", err)
	}
}

func TestWritableLayoutSkipsReadOnlyPrefix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this case relies on")
	}
	root := t.TempDir()
	blocked := filepath.Join(root, "blocked")
	fallback := filepath.Join(root, "fallback")
	if err := os.MkdirAll(filepath.Join(blocked, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(blocked, "bin"), 0555); err != nil {
		t.Fatal(err)
	}
	usePrefixes(t, blocked, fallback)
	usePolkitDirectories(t, filepath.Join(root, "actions"))
	target, err := writableLayout()
	if err != nil {
		t.Fatal(err)
	}
	if target.prefix != fallback {
		t.Fatalf("got prefix %s, want the writable one %s", target.prefix, fallback)
	}
}

func TestWritableLayoutMovesThePolkitActionOffAReadOnlyDirectory(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, "blocked")
	fallback := filepath.Join(root, "etc", "polkit-1", "actions")
	if err := os.WriteFile(blocked, nil, 0644); err != nil {
		t.Fatal(err)
	}
	usePrefixes(t, filepath.Join(root, "prefix"))
	usePolkitDirectories(t, filepath.Join(blocked, "actions"), fallback)
	target, err := writableLayout()
	if err != nil {
		t.Fatal(err)
	}
	if target.polkit != filepath.Join(fallback, polkitPolicyName) {
		t.Fatalf("got polkit action %s, want it in %s", target.polkit, fallback)
	}
	usePolkitDirectories(t, filepath.Join(blocked, "actions"))
	if _, err := writableLayout(); err == nil {
		t.Fatal("an install without a usable polkit directory was accepted")
	}
}

func TestWritableLayoutReportsWhenNoPrefixAccepts(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0644); err != nil {
		t.Fatal(err)
	}
	usePrefixes(t, blocked)
	if _, err := writableLayout(); err == nil {
		t.Fatal("an unusable prefix was reported as an install target")
	}
}

func TestRelocatedLayoutStaysInScannedDirectories(t *testing.T) {
	relocated := layoutFor("/opt/cpak")
	if relocated.polkit != filepath.Join(polkitActionsPaths[0], polkitPolicyName) {
		t.Fatalf("the relocated polkit action is not where polkitd looks: %s", relocated.polkit)
	}
	if relocated.serviceDirectory() != "/opt/cpak/share/dbus-1/system-services" {
		t.Fatalf("the relocated service directory is not published: %s", relocated.serviceDirectory())
	}
	standard := layoutFor(standardPrefix)
	if standard.polkit != "/usr/share/polkit-1/actions/it.cpak.system.policy" {
		t.Fatalf("the standard install moved its polkit action: %s", standard.polkit)
	}
	if standard.serviceDirectory() != "" {
		t.Fatalf("the standard install declares a redundant service directory: %s", standard.serviceDirectory())
	}
}

func TestNixStoreExecutableUsesItsDeclarativeIntegration(t *testing.T) {
	binary := "/nix/store/0123456789-cpak-2.10.16/bin/cpak"
	got, ok := declarativeLayoutForExecutable(binary)
	if !ok {
		t.Fatal("Nix store executable was not recognized")
	}
	prefix := "/nix/store/0123456789-cpak-2.10.16"
	if got.binary != binary || got.service != filepath.Join(prefix, "share/dbus-1/system-services", serviceFileName) {
		t.Fatalf("declarative layout: %+v", got)
	}
	if got.storage != filepath.Join(prefix, "bin", "cpak-storaged") {
		t.Fatalf("declarative storage service: %s", got.storage)
	}
	if got.polkit != filepath.Join(prefix, "share/polkit-1/actions", polkitPolicyName) {
		t.Fatalf("declarative polkit action: %s", got.polkit)
	}
	if got.policy != filepath.Join(prefix, "share/dbus-1/system.d", "it.cpak.SystemAuthority1.conf") {
		t.Fatalf("declarative bus policy: %s", got.policy)
	}
}

func TestDeclarativeLayoutRejectsPathsOutsideTheNixStore(t *testing.T) {
	for _, binary := range []string{
		"/usr/local/bin/cpak",
		"/nix/store/cpak/bin/other",
		"/nix/store/cpak/libexec/bin/cpak",
	} {
		if _, ok := declarativeLayoutForExecutable(binary); ok {
			t.Fatalf("non-package executable was accepted: %s", binary)
		}
	}
}

func TestSameFileFollowsTheConfiguredSymlink(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "cpak")
	if err := os.WriteFile(target, []byte("cpak"), 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "configured-cpak")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if !sameFile(link, target) {
		t.Fatal("configured symlink did not resolve to the package file")
	}
	if sameFile(filepath.Join(directory, "missing"), target) {
		t.Fatal("missing system integration was accepted")
	}
}

func TestRenderedIntegrationFollowsTheResolvedPrefix(t *testing.T) {
	relocated := layoutFor("/opt/cpak")
	service := string(renderAsset(serviceFile, "@BINARY@", relocated.binary))
	if !strings.Contains(service, "Exec=/opt/cpak/bin/cpak system-authority\n") {
		t.Fatalf("the bus service does not activate the installed binary: %s", service)
	}
	policy := string(renderAsset(busPolicy, "@SERVICEDIR@", servicedirElement(relocated)))
	if !strings.Contains(policy, "<servicedir>/opt/cpak/share/dbus-1/system-services</servicedir>\n") {
		t.Fatalf("the bus policy does not publish the relocated service directory: %s", policy)
	}
	standard := string(renderAsset(busPolicy, "@SERVICEDIR@", servicedirElement(layoutFor(standardPrefix))))
	if strings.Contains(standard, "<servicedir>") {
		t.Fatalf("the standard install adds a service directory it does not need: %s", standard)
	}
	for name, rendered := range map[string]string{"service": service, "policy": policy, "standard policy": standard} {
		if strings.Contains(rendered, "@") {
			t.Fatalf("the %s kept an unrendered placeholder: %s", name, rendered)
		}
	}
}

func TestSessionSearchPathKeepsSystemDirectories(t *testing.T) {
	relocated := layoutFor("/opt/cpak").sessionSearchPath(sddmSessions, ":")
	want := "/opt/cpak/share/wayland-sessions:/usr/local/share/wayland-sessions:" + DefaultSystemSessions
	if relocated != want {
		t.Fatalf("got %s, want %s", relocated, want)
	}
	standard := layoutFor(standardPrefix).sessionSearchPath(sddmSessions, ":")
	if standard != "/usr/local/share/wayland-sessions:"+DefaultSystemSessions {
		t.Fatalf("the standard search path repeats or drops a directory: %s", standard)
	}
}

// SDDM reads SessionDir as a comma separated list, so a colon makes the whole
// value one directory name that does not exist. The greeter then offers no
// sessions, and on a Wayland only machine that is every desktop on the host at
// once, recoverable only from a TTY. The separator is the display manager's
// and never cpak's.
func TestEachDisplayManagerGetsTheSeparatorItReads(t *testing.T) {
	target := layoutFor("/opt/cpak")

	sddm := string(renderAsset(sddmConfig, "@SESSIONS@", target.sessionSearchPath(sddmSessions, sddmSeparator)))
	if !strings.Contains(sddm, "SessionDir=/opt/cpak/share/wayland-sessions,") {
		t.Fatalf("SDDM is not given a comma separated list:\n%s", sddm)
	}
	if strings.Contains(sddm, "wayland-sessions:") {
		t.Fatalf("SDDM is given a colon, which it reads as part of a directory name:\n%s", sddm)
	}

	lightdm := string(renderAsset(lightdmConfig, "@SESSIONS@", target.sessionSearchPath(lightdmSessions, lightdmSeparator)))
	if !strings.Contains(lightdm, "sessions-directory=/opt/cpak/share/wayland-sessions:") {
		t.Fatalf("LightDM is not given the colon separated list its own default uses:\n%s", lightdm)
	}
}

// Whatever the separator, the directories a display manager already scanned
// have to stay in the list: replacing its search path is what makes dropping
// one of them hide every session the distribution installed.
func TestNoSeparatorLosesADirectory(t *testing.T) {
	for _, separator := range []string{",", ":"} {
		path := layoutFor("/opt/cpak").sessionSearchPath(sddmSessions, separator)
		parts := strings.Split(path, separator)
		if len(parts) != 3 {
			t.Fatalf("%q produced %d directories: %s", separator, len(parts), path)
		}
		for _, part := range parts {
			if !strings.HasPrefix(part, "/") || strings.ContainsAny(part, ",:") {
				t.Fatalf("%q produced a directory that is not one: %q", separator, part)
			}
		}
	}
}
