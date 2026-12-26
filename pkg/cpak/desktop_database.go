/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package cpak

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const desktopDatabaseName = "mimeinfo.cache"

func refreshDesktopDatabase() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	directory := filepath.Join(home, ".local", "share", "applications")
	if _, err = os.Stat(directory); os.IsNotExist(err) {
		return nil
	}
	executable, err := exec.LookPath("update-desktop-database")
	if errors.Is(err, exec.ErrNotFound) {
		return writeDesktopDatabase(directory)
	}
	if err != nil {
		return err
	}
	return exec.Command(executable, directory).Run()
}

// writeDesktopDatabase does the work of update-desktop-database on hosts that
// do not ship it. Launchers only look for link and file handlers in this cache.
func writeDesktopDatabase(directory string) error {
	handlers := map[string][]string{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == directory {
				return walkErr
			}
			return nil
		}
		if entry.IsDir() || filepath.Ext(path) != ".desktop" {
			return nil
		}
		if info, statErr := os.Stat(path); statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		relative, relErr := filepath.Rel(directory, path)
		if relErr != nil {
			return relErr
		}
		id := strings.ReplaceAll(relative, string(filepath.Separator), "-")
		for _, mimeType := range desktopEntryMimeTypes(string(content)) {
			handlers[mimeType] = append(handlers[mimeType], id)
		}
		return nil
	})
	if err != nil {
		return err
	}

	mimeTypes := make([]string, 0, len(handlers))
	for mimeType := range handlers {
		mimeTypes = append(mimeTypes, mimeType)
	}
	sort.Strings(mimeTypes)
	var content strings.Builder
	content.WriteString("[MIME Cache]\n")
	for _, mimeType := range mimeTypes {
		content.WriteString(mimeType + "=" + strings.Join(handlers[mimeType], ";") + ";\n")
	}

	temporary, err := os.CreateTemp(directory, "."+desktopDatabaseName+"-")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, err = temporary.WriteString(content.String())
	if err = errors.Join(err, temporary.Chmod(0o644), temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), filepath.Join(directory, desktopDatabaseName))
}

// desktopEntryMimeTypes lists the types a desktop entry handles, without
// duplicates. An entry marked as hidden counts as deleted and handles nothing.
func desktopEntryMimeTypes(content string) []string {
	var value string
	hidden, inEntry := false, false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if group, ok := desktopEntryGroup(line); ok {
			inEntry = group == "[Desktop Entry]"
			continue
		}
		key, keyValue, ok := desktopEntryKey(line)
		if !inEntry || !ok {
			continue
		}
		switch key {
		case "MimeType":
			value = keyValue
		case "Hidden":
			hidden = strings.TrimSpace(keyValue) == "true"
		}
	}
	if hidden {
		return nil
	}
	seen := map[string]bool{}
	var mimeTypes []string
	for _, mimeType := range strings.Split(value, ";") {
		mimeType = strings.TrimSpace(mimeType)
		major, minor, found := strings.Cut(mimeType, "/")
		if !found || major == "" || minor == "" || strings.ContainsAny(mimeType, "=[] \t") || seen[mimeType] {
			continue
		}
		seen[mimeType] = true
		mimeTypes = append(mimeTypes, mimeType)
	}
	return mimeTypes
}
