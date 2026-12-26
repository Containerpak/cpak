/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"context"
	"fmt"
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	loginDestination      = "org.freedesktop.login1"
	loginManagerInterface = "org.freedesktop.login1.Manager"
	loginSessionInterface = "org.freedesktop.login1.Session"
	loginSeatInterface    = "org.freedesktop.login1.Seat"
	loginObjectPath       = dbus.ObjectPath("/org/freedesktop/login1")
	loginSessionPrefix    = "/org/freedesktop/login1/session/"
	loginSeatPrefix       = "/org/freedesktop/login1/seat/"
)

// The calls a desktop makes about the computer as a whole. logind asks polkit
// about the ones that need it, on behalf of the user who logged in.
var loginManagerCalls = map[string]bool{
	"GetSeat": true, "GetUser": true, "ListInhibitors": true, "ListSeats": true,
	"ListSessions": true, "ListUsers": true, "Inhibit": true,
	"PowerOff": true, "PowerOffWithFlags": true, "CanPowerOff": true,
	"Reboot": true, "RebootWithFlags": true, "CanReboot": true,
	"Suspend": true, "SuspendWithFlags": true, "CanSuspend": true,
	"Hibernate": true, "HibernateWithFlags": true, "CanHibernate": true,
	"HybridSleep": true, "HybridSleepWithFlags": true, "CanHybridSleep": true,
	"SuspendThenHibernate": true, "SuspendThenHibernateWithFlags": true, "CanSuspendThenHibernate": true,
	"Sleep": true, "CanSleep": true,
}

// The calls about one session, which are only let through for the session this
// proxy was started for.
var loginOwnSessionCalls = map[string]bool{
	"GetSession": true, "ActivateSession": true, "LockSession": true,
	"UnlockSession": true, "TerminateSession": true,
}

var loginSessionCalls = map[string]bool{
	"Activate": true, "Lock": true, "Unlock": true, "Terminate": true,
	"SetIdleHint": true, "SetLockedHint": true, "SetType": true, "SetDisplay": true,
	"TakeControl": true, "ReleaseControl": true, "TakeDevice": true,
	"ReleaseDevice": true, "PauseDeviceComplete": true, "SetBrightness": true,
}

// systemBus reports whether the proxy stands in front of the system bus.
func (o Options) systemBus() bool {
	return o.Bluetooth || o.LoginSession != ""
}

func (p *Proxy) currentLoginSender() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loginSender
}

func (p *Proxy) isLoginSender(sender string) bool {
	owner := p.currentLoginSender()
	return p.options.LoginSession != "" && owner != "" && sender == owner
}

func (p *Proxy) watchLoginOwner(ctx context.Context, signals <-chan *dbus.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case signal, open := <-signals:
			if !open {
				return
			}
			if signal == nil || len(signal.Body) != 3 || signal.Body[0] != loginDestination {
				continue
			}
			owner, ok := signal.Body[2].(string)
			if !ok {
				continue
			}
			p.mu.Lock()
			p.loginSender = owner
			p.mu.Unlock()
		}
	}
}

func loginBusCallAllowed(session, loginSender, destination string, path dbus.ObjectPath, interfaceName, member string, body []any) bool {
	if destination == loginDestination || loginSender != "" && destination == loginSender {
		return loginCallAllowed(session, path, interfaceName, member, body)
	}
	if destination != "org.freedesktop.DBus" || path != dbus.ObjectPath("/org/freedesktop/DBus") || interfaceName != "org.freedesktop.DBus" {
		return false
	}
	switch member {
	case "Hello", "GetId", "AddMatch", "RemoveMatch":
		return true
	case "GetNameOwner", "NameHasOwner":
		return len(body) == 1 && body[0] == loginDestination
	case "StartServiceByName":
		return len(body) == 2 && body[0] == loginDestination
	}
	return false
}

func loginCallAllowed(session string, path dbus.ObjectPath, interfaceName, member string, body []any) bool {
	switch interfaceName {
	case "org.freedesktop.DBus.Properties":
		return member == "Get" || member == "GetAll"
	case "org.freedesktop.DBus.Introspectable":
		return member == "Introspect"
	case "org.freedesktop.DBus.Peer":
		return member == "Ping"
	case loginManagerInterface:
		if path != loginObjectPath {
			return false
		}
		if loginOwnSessionCalls[member] {
			return len(body) > 0 && body[0] == session
		}
		return loginManagerCalls[member]
	case loginSessionInterface:
		return loginSessionCalls[member] && isLoginSessionPath(session, path)
	case loginSeatInterface:
		return (member == "SwitchTo" || member == "SwitchToNext" || member == "SwitchToPrevious") &&
			strings.HasPrefix(string(path), loginSeatPrefix)
	}
	return false
}

func isLoginSessionPath(session string, path dbus.ObjectPath) bool {
	name, found := strings.CutPrefix(string(path), loginSessionPrefix)
	return found && name == busLabel(session)
}

// busLabel escapes a name the way systemd does for the last element of an
// object path: letters and digits stay, except for a leading digit.
func busLabel(name string) string {
	if name == "" {
		return "_"
	}
	var label strings.Builder
	for index := 0; index < len(name); index++ {
		character := name[index]
		letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		digit := character >= '0' && character <= '9'
		if letter || digit && index > 0 {
			label.WriteByte(character)
			continue
		}
		fmt.Fprintf(&label, "_%02x", character)
	}
	return label.String()
}

// ValidLoginSession reports whether a value can be a logind session identifier.
func ValidLoginSession(session string) bool {
	if session == "" || len(session) > 255 {
		return false
	}
	for _, character := range session {
		if (character < '0' || character > '9') && (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') {
			return false
		}
	}
	return true
}
