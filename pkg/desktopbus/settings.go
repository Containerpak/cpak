/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"context"
	"sync"

	"github.com/godbus/dbus/v5"
)

var exposedSettings = map[string]map[string]dbus.Signature{
	appearanceNamespace: {
		"color-scheme":   dbus.SignatureOf(uint32(0)),
		"contrast":       dbus.SignatureOf(uint32(0)),
		"reduced-motion": dbus.SignatureOf(uint32(0)),
		"accent-color":   dbus.SignatureOf(struct{ R, G, B float64 }{}),
	},
	interfaceNamespace: {
		"color-scheme":      dbus.SignatureOf(""),
		"gtk-theme":         dbus.SignatureOf(""),
		"icon-theme":        dbus.SignatureOf(""),
		"cursor-theme":      dbus.SignatureOf(""),
		"cursor-size":       dbus.SignatureOf(int32(0)),
		"accent-color":      dbus.SignatureOf(""),
		"font-antialiasing": dbus.SignatureOf(""),
		"font-hinting":      dbus.SignatureOf(""),
		"font-rgba-order":   dbus.SignatureOf(""),
	},
}

type settingsView struct {
	mu      sync.RWMutex
	values  map[string]map[string]dbus.Variant
	pinned  map[string]map[string]bool
	clients map[*serializedConn]struct{}
	sender  func() string
}

func newSettingsView(options Options, sender func() string) *settingsView {
	view := &settingsView{
		values:  map[string]map[string]dbus.Variant{appearanceNamespace: {}, interfaceNamespace: {}},
		pinned:  map[string]map[string]bool{appearanceNamespace: {}, interfaceNamespace: {}},
		clients: map[*serializedConn]struct{}{},
		sender:  sender,
	}
	scheme := "default"
	switch options.ColorScheme {
	case 1:
		scheme = "prefer-dark"
	case 2:
		scheme = "prefer-light"
	}
	view.values[appearanceNamespace]["color-scheme"] = dbus.MakeVariant(options.ColorScheme)
	view.values[appearanceNamespace]["contrast"] = dbus.MakeVariant(uint32(0))
	view.values[interfaceNamespace]["color-scheme"] = dbus.MakeVariant(scheme)
	view.values[interfaceNamespace]["font-antialiasing"] = dbus.MakeVariant(fontSetting(options.FontAntialiasing, "grayscale"))
	view.values[interfaceNamespace]["font-hinting"] = dbus.MakeVariant(fontSetting(options.FontHinting, "slight"))
	view.values[interfaceNamespace]["font-rgba-order"] = dbus.MakeVariant(fontSetting(options.FontRGBAOrder, "rgb"))
	if options.DefaultIconTheme != "" {
		view.values[interfaceNamespace]["icon-theme"] = dbus.MakeVariant(options.DefaultIconTheme)
	}
	if options.IconTheme != "" {
		view.values[interfaceNamespace]["icon-theme"] = dbus.MakeVariant(options.IconTheme)
		view.pinned[interfaceNamespace]["icon-theme"] = true
	}
	return view
}

func (v *settingsView) answer(call *dbus.Message, member string) ([]any, string, string) {
	switch member {
	case "Read", "ReadOne":
		if len(call.Body) != 2 {
			return nil, errorInvalidArgs, "expected a namespace and a key"
		}
		namespace, _ := call.Body[0].(string)
		key, _ := call.Body[1].(string)
		value, found := v.lookup(namespace, key)
		if !found {
			return nil, errorPortalNotFound, "requested setting not found"
		}
		if member == "Read" {
			// Read predates ReadOne and wraps its value in a second variant,
			// which is what the toolkits that still call it unwrap.
			return []any{dbus.MakeVariant(value)}, "", ""
		}
		return []any{value}, "", ""
	case "ReadAll":
		if len(call.Body) != 1 {
			return nil, errorInvalidArgs, "expected namespaces"
		}
		patterns, _ := call.Body[0].([]string)
		if len(patterns) == 0 {
			patterns = []string{""}
		}
		result := map[string]map[string]dbus.Variant{}
		for name, values := range v.snapshot() {
			for _, pattern := range patterns {
				if namespaceMatches(pattern, name) {
					result[name] = values
				}
			}
		}
		return []any{result}, "", ""
	}
	return nil, errorUnknownMethod, "unknown method"
}

func (v *settingsView) snapshot() map[string]map[string]dbus.Variant {
	v.mu.RLock()
	defer v.mu.RUnlock()
	copied := make(map[string]map[string]dbus.Variant, len(v.values))
	for namespace, values := range v.values {
		inner := make(map[string]dbus.Variant, len(values))
		for key, value := range values {
			inner[key] = value
		}
		copied[namespace] = inner
	}
	return copied
}

func (v *settingsView) lookup(namespace, key string) (dbus.Variant, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	value, found := v.values[namespace][key]
	return value, found
}

func (v *settingsView) attach(client *serializedConn) func() {
	v.mu.Lock()
	v.clients[client] = struct{}{}
	v.mu.Unlock()
	return func() {
		v.mu.Lock()
		delete(v.clients, client)
		v.mu.Unlock()
	}
}

func (v *settingsView) update(namespace, key string, value dbus.Variant) {
	signature, exposed := exposedSettings[namespace][key]
	if !exposed || value.Signature() != signature || !validSettingValue(key, value) {
		return
	}
	v.mu.Lock()
	if v.pinned[namespace][key] {
		v.mu.Unlock()
		return
	}
	if current, found := v.values[namespace][key]; found && current.String() == value.String() {
		v.mu.Unlock()
		return
	}
	v.values[namespace][key] = value
	clients := make([]*serializedConn, 0, len(v.clients))
	for client := range v.clients {
		clients = append(clients, client)
	}
	v.mu.Unlock()
	signal := settingChangedSignal(v.sender(), namespace, key, value)
	for _, client := range clients {
		_ = client.writeSyntheticMessage(signal)
	}
}

func validSettingValue(key string, value dbus.Variant) bool {
	if _, font := fontSettingValues[key]; font {
		text, _ := value.Value().(string)
		return ValidFontSetting(key, text)
	}
	return true
}

func settingChangedSignal(sender, namespace, key string, value dbus.Variant) *dbus.Message {
	headers := map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:      dbus.MakeVariant(portalObjectPath),
		dbus.FieldInterface: dbus.MakeVariant(settingsInterface),
		dbus.FieldMember:    dbus.MakeVariant("SettingChanged"),
		dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(namespace, key, value)),
	}
	if sender != "" {
		headers[dbus.FieldSender] = dbus.MakeVariant(sender)
	}
	return &dbus.Message{Type: dbus.TypeSignal, Headers: headers, Body: []any{namespace, key, value}}
}

func (v *settingsView) follow(ctx context.Context, address string) {
	if address == "" {
		return
	}
	connection, err := dbus.Connect(address)
	if err != nil {
		return
	}
	defer connection.Close()
	signals := make(chan *dbus.Signal, 16)
	connection.Signal(signals)
	if err = connection.AddMatchSignal(
		dbus.WithMatchObjectPath(portalObjectPath),
		dbus.WithMatchInterface(settingsInterface),
		dbus.WithMatchMember("SettingChanged"),
	); err != nil {
		return
	}
	var all map[string]map[string]dbus.Variant
	portal := connection.Object(portalDestination, portalObjectPath)
	if portal.CallWithContext(ctx, settingsInterface+".ReadAll", 0, []string{appearanceNamespace, interfaceNamespace}).Store(&all) == nil {
		for namespace, values := range all {
			for key, value := range values {
				v.update(namespace, key, value)
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case signal, open := <-signals:
			if !open {
				return
			}
			if signal.Name != settingsInterface+".SettingChanged" || len(signal.Body) != 3 {
				continue
			}
			namespace, _ := signal.Body[0].(string)
			key, _ := signal.Body[1].(string)
			value, ok := signal.Body[2].(dbus.Variant)
			if ok {
				v.update(namespace, key, value)
			}
		}
	}
}
