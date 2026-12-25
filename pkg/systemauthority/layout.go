/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package systemauthority

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	standardPrefix   = "/usr/local"
	nixStorePrefix   = "/nix/store"
	busPolicyPath    = "/etc/dbus-1/system.d/it.cpak.SystemAuthority1.conf"
	serviceFileName  = "it.cpak.SystemAuthority1.service"
	polkitPolicyName = "it.cpak.system.policy"
)

// Image based systems keep the standard prefix read-only, so the integration
// falls back to the first prefix that accepts a privileged write.
var installPrefixes = []string{standardPrefix, "/opt/cpak", "/var/lib/cpak"}

// Every polkitd reads the first directory. The second one is read since polkit
// 124 and is the only choice on image based systems, where /usr is read-only.
var polkitActionsPaths = []string{"/usr/share/polkit-1/actions", "/etc/polkit-1/actions"}

type layout struct {
	prefix   string
	binary   string
	storage  string
	service  string
	policy   string
	polkit   string
	sessions string
}

func layoutFor(prefix string) layout {
	l := layout{
		prefix:   prefix,
		binary:   filepath.Join(prefix, "bin", "cpak"),
		storage:  filepath.Join(prefix, "bin", "cpak-storaged"),
		service:  filepath.Join(prefix, "share", "dbus-1", "system-services", serviceFileName),
		policy:   busPolicyPath,
		polkit:   filepath.Join(polkitActionsPaths[0], polkitPolicyName),
		sessions: filepath.Join(prefix, "share", "wayland-sessions"),
	}
	return l
}

func (l layout) standard() bool {
	return l.prefix == standardPrefix
}

// dataDirectory is what belongs in XDG_DATA_DIRS: a display manager appends
// wayland-sessions to every entry itself.
func (l layout) dataDirectory() string {
	return filepath.Join(l.prefix, "share")
}

func (l layout) registry() Registry {
	return Registry{
		RegistryDirectory: DefaultRegistryDirectory,
		SessionDirectory:  l.sessions,
		SystemSessions:    DefaultSystemSessions,
		LauncherPath:      l.binary,
		OwnerUID:          0,
	}
}

// sessionSearchPath keeps the distribution sessions reachable: a display
// manager replaces its search path with the configured one, so dropping the
// directories it scans by default would hide every session already installed.
//
// The separator belongs to the display manager and not to cpak. SDDM documents
// SessionDir as a comma separated list and reads a colon as part of a single
// directory name, which leaves it with one path that does not exist and a
// greeter with no sessions at all. On a machine with only Wayland sessions
// that locks every desktop out at once, so this is not a formatting detail.
func (l layout) sessionSearchPath(standard []string, separator string) string {
	directories := []string{l.sessions}
	for _, path := range standard {
		if path != l.sessions {
			directories = append(directories, path)
		}
	}
	return strings.Join(directories, separator)
}

// serviceDirectory is declared to the bus only when it sits outside the
// standard search path; dbus honours a servicedir written in any file of an
// included configuration directory.
func (l layout) serviceDirectory() string {
	if l.standard() {
		return ""
	}
	return filepath.Dir(l.service)
}

func writableLayout() (layout, error) {
	for _, prefix := range installPrefixes {
		l := layoutFor(prefix)
		if err := probeWritable(filepath.Dir(l.binary)); err != nil {
			continue
		}
		for _, directory := range polkitActionsPaths {
			if err := probeWritable(directory); err == nil {
				l.polkit = filepath.Join(directory, polkitPolicyName)
				return l, nil
			}
		}
		return layout{}, errors.New("no writable polkit directory for the system integration")
	}
	return layout{}, errors.New("no writable prefix for the system integration")
}

func installedLayout() (layout, bool) {
	for _, prefix := range installPrefixes {
		l := layoutFor(prefix)
		if trustedFile(l.binary) {
			for _, directory := range polkitActionsPaths {
				if path := filepath.Join(directory, polkitPolicyName); trustedFile(path) {
					l.polkit = path
					break
				}
			}
			return l, true
		}
	}
	if l, ok := declarativeLayout(); ok && trustedFile(l.binary) {
		return l, true
	}
	return layoutFor(standardPrefix), false
}

// InstalledExecutable returns the trusted system copy usable on this host.
func InstalledExecutable() (string, bool) {
	if AppArmorUserNamespacesRestricted() {
		return AppArmorRuntimeExecutable()
	}
	target, found := installedLayout()
	if !found {
		return "", false
	}
	return target.binary, true
}

func declarativeLayout() (layout, bool) {
	binary, err := os.Executable()
	if err != nil {
		return layout{}, false
	}
	if resolved, resolveErr := filepath.EvalSymlinks(binary); resolveErr == nil {
		binary = resolved
	}
	return declarativeLayoutForExecutable(binary)
}

// Declarative reports whether the running binary belongs to a Nix store path.
func Declarative() bool {
	_, ok := declarativeLayout()
	return ok
}

func declarativeLayoutForExecutable(binary string) (layout, bool) {
	clean := filepath.Clean(binary)
	relative, err := filepath.Rel(nixStorePrefix, clean)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return layout{}, false
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 3 || parts[1] != "bin" || parts[2] != "cpak" {
		return layout{}, false
	}
	prefix := filepath.Join(nixStorePrefix, parts[0])
	return layout{
		prefix:   prefix,
		binary:   clean,
		storage:  filepath.Join(prefix, "bin", "cpak-storaged"),
		service:  filepath.Join(prefix, "share", "dbus-1", "system-services", serviceFileName),
		policy:   filepath.Join(prefix, "share", "dbus-1", "system.d", "it.cpak.SystemAuthority1.conf"),
		polkit:   filepath.Join(prefix, "share", "polkit-1", "actions", polkitPolicyName),
		sessions: filepath.Join(prefix, "share", "wayland-sessions"),
	}, true
}

func probeWritable(directory string) error {
	if err := os.MkdirAll(directory, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".cpak-")
	if err != nil {
		return err
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return os.Remove(path)
}

func trustedFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0
}
