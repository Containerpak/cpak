/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestLoginBusReachesOnlyItsOwnSession(t *testing.T) {
	const bus = "org.freedesktop.DBus"
	for _, test := range []struct {
		name        string
		destination string
		path        dbus.ObjectPath
		iface       string
		member      string
		body        []any
		allowed     bool
	}{
		{"own session control", loginDestination, "/org/freedesktop/login1/session/_32", loginSessionInterface, "TakeControl", []any{false}, true},
		{"own session by owner", ":1.7", "/org/freedesktop/login1/session/_32", loginSessionInterface, "TakeDevice", nil, true},
		{"another session", loginDestination, "/org/freedesktop/login1/session/_33", loginSessionInterface, "TakeControl", []any{false}, false},
		{"the session alias", loginDestination, "/org/freedesktop/login1/session/auto", loginSessionInterface, "TakeControl", []any{false}, false},
		{"own session lookup", loginDestination, loginObjectPath, loginManagerInterface, "GetSession", []any{"2"}, true},
		{"other session lookup", loginDestination, loginObjectPath, loginManagerInterface, "GetSession", []any{"3"}, false},
		{"other session end", loginDestination, loginObjectPath, loginManagerInterface, "TerminateSession", []any{"3"}, false},
		{"power off", loginDestination, loginObjectPath, loginManagerInterface, "PowerOff", []any{true}, true},
		{"user end", loginDestination, loginObjectPath, loginManagerInterface, "TerminateUser", []any{uint32(1000)}, false},
		{"user linger", loginDestination, loginObjectPath, loginManagerInterface, "SetUserLinger", nil, false},
		{"property change", loginDestination, loginObjectPath, "org.freedesktop.DBus.Properties", "Set", nil, false},
		{"switch terminal", loginDestination, "/org/freedesktop/login1/seat/seat0", loginSeatInterface, "SwitchTo", []any{uint32(2)}, true},
		{"seat end", loginDestination, "/org/freedesktop/login1/seat/seat0", loginSeatInterface, "Terminate", nil, false},
		{"owner lookup", bus, "/org/freedesktop/DBus", bus, "GetNameOwner", []any{loginDestination}, true},
		{"other owner lookup", bus, "/org/freedesktop/DBus", bus, "GetNameOwner", []any{"org.freedesktop.systemd1"}, false},
		{"other service", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartUnit", nil, false},
	} {
		if got := loginBusCallAllowed("2", ":1.7", test.destination, test.path, test.iface, test.member, test.body); got != test.allowed {
			t.Errorf("%s: allowed %t, want %t", test.name, got, test.allowed)
		}
	}
}

func TestLoginBusCarriesOnlyLogindBack(t *testing.T) {
	proxy := &Proxy{options: Options{LoginSession: "2"}, loginSender: ":1.7"}
	state := &connectionState{}
	message := func(kind dbus.Type, sender string) *dbus.Message {
		return &dbus.Message{Type: kind, Headers: map[dbus.HeaderField]dbus.Variant{dbus.FieldSender: dbus.MakeVariant(sender)}}
	}
	if !proxy.upstreamMessageAllowed(state, message(dbus.TypeSignal, ":1.7")) || !proxy.upstreamMessageAllowed(state, message(dbus.TypeMethodReply, ":1.7")) {
		t.Fatal("a logind message was refused")
	}
	if proxy.upstreamMessageAllowed(state, message(dbus.TypeMethodCall, ":1.7")) {
		t.Fatal("a call into the login session was allowed")
	}
	if proxy.upstreamMessageAllowed(state, message(dbus.TypeSignal, ":1.8")) {
		t.Fatal("a signal of another service was allowed")
	}
}

func TestLoginSessionIdentifiers(t *testing.T) {
	for value, valid := range map[string]bool{"2": true, "c12": true, "": false, "../2": false, "2 --bluetooth": false} {
		if ValidLoginSession(value) != valid {
			t.Errorf("session %q: valid %t", value, !valid)
		}
	}
	for value, label := range map[string]string{"2": "_32", "c2": "c2", "12": "_312"} {
		if got := busLabel(value); got != label {
			t.Errorf("label of %q: got %q, want %q", value, got, label)
		}
	}
}
