/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

func settingsCall(member string, body ...any) *dbus.Message {
	return &dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldPath:      dbus.MakeVariant(portalObjectPath),
			dbus.FieldInterface: dbus.MakeVariant(settingsInterface),
			dbus.FieldMember:    dbus.MakeVariant(member),
		},
		Body: body,
	}
}

func TestSettingsViewStartsFromLaunchValues(t *testing.T) {
	view := newSettingsView(Options{ColorScheme: 1, IconTheme: "Sinty"}, func() string { return "" })
	body, errorName, _ := view.answer(settingsCall("ReadOne", interfaceNamespace, "color-scheme"), "ReadOne")
	if errorName != "" || body[0].(dbus.Variant).Value() != "prefer-dark" {
		t.Fatalf("color-scheme = %v, %s", body, errorName)
	}
	body, _, _ = view.answer(settingsCall("ReadOne", interfaceNamespace, "icon-theme"), "ReadOne")
	if body[0].(dbus.Variant).Value() != "Sinty" {
		t.Fatalf("icon-theme = %v", body)
	}
	if _, errorName, _ = view.answer(settingsCall("ReadOne", interfaceNamespace, "gtk-theme"), "ReadOne"); errorName != errorPortalNotFound {
		t.Fatalf("an unknown host theme was answered: %s", errorName)
	}
}

func TestSettingsViewFollowsOnlyExposedHostKeys(t *testing.T) {
	view := newSettingsView(Options{IconTheme: "Sinty"}, func() string { return "" })
	view.update(interfaceNamespace, "gtk-theme", dbus.MakeVariant("Singularity-e66100-dark"))
	view.update(interfaceNamespace, "gtk-theme", dbus.MakeVariant(uint32(3)))
	view.update(interfaceNamespace, "icon-theme", dbus.MakeVariant("Adwaita"))
	view.update(interfaceNamespace, "font-hinting", dbus.MakeVariant("sideways"))
	view.update("org.gnome.desktop.privacy", "remember-recent-files", dbus.MakeVariant(true))
	view.update(appearanceNamespace, "accent-color", dbus.MakeVariant(struct{ R, G, B float64 }{0.9, 0.4, 0}))
	all := view.snapshot()
	if all[interfaceNamespace]["gtk-theme"].Value() != "Singularity-e66100-dark" {
		t.Fatalf("gtk-theme = %v", all[interfaceNamespace]["gtk-theme"])
	}
	if all[interfaceNamespace]["icon-theme"].Value() != "Sinty" {
		t.Fatal("the icon theme cpak chose for the sandbox was replaced")
	}
	if all[interfaceNamespace]["font-hinting"].Value() != "slight" {
		t.Fatal("an invalid font setting was accepted")
	}
	if _, found := all["org.gnome.desktop.privacy"]; found {
		t.Fatal("a namespace outside the exposed settings was passed on")
	}
	if _, found := all[appearanceNamespace]["accent-color"]; !found {
		t.Fatal("the accent colour was not passed on")
	}
}

func TestDefaultIconThemeFollowsTheHost(t *testing.T) {
	view := newSettingsView(Options{DefaultIconTheme: "Papirus"}, func() string { return "" })
	if value, _ := view.lookup(interfaceNamespace, "icon-theme"); value.Value() != "Papirus" {
		t.Fatalf("icon-theme = %v", value)
	}
	view.update(interfaceNamespace, "icon-theme", dbus.MakeVariant("Iride"))
	if value, _ := view.lookup(interfaceNamespace, "icon-theme"); value.Value() != "Iride" {
		t.Fatalf("the host icon theme did not replace the default: %v", value)
	}
}

func TestSettingsViewReadAllMatchesPatterns(t *testing.T) {
	view := newSettingsView(Options{}, func() string { return "" })
	body, _, _ := view.answer(settingsCall("ReadAll", []string{"org.gnome.*"}), "ReadAll")
	result := body[0].(map[string]map[string]dbus.Variant)
	if _, found := result[interfaceNamespace]; !found || len(result) != 1 {
		t.Fatalf("ReadAll(org.gnome.*) = %v", result)
	}
}

func TestSettingsViewSignalsChangesToClients(t *testing.T) {
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	left := unixConnection(t, sockets[0])
	right := unixConnection(t, sockets[1])
	defer left.Close()
	defer right.Close()
	view := newSettingsView(Options{}, func() string { return ":1.7" })
	detach := view.attach(&serializedConn{UnixConn: left})
	view.update(interfaceNamespace, "gtk-theme", dbus.MakeVariant("Singularity-3584e4-light"))
	view.update(interfaceNamespace, "gtk-theme", dbus.MakeVariant("Singularity-3584e4-light"))
	detach()
	view.update(interfaceNamespace, "gtk-theme", dbus.MakeVariant("Singularity-3584e4-dark"))
	left.Close()
	var received bytes.Buffer
	if _, err = received.ReadFrom(right); err != nil {
		t.Fatal(err)
	}
	message, err := dbus.DecodeMessage(&received)
	if err != nil {
		t.Fatal(err)
	}
	if member, _ := headerValue[string](message, dbus.FieldMember); member != "SettingChanged" {
		t.Fatalf("member = %s", member)
	}
	if sender, _ := headerValue[string](message, dbus.FieldSender); sender != ":1.7" {
		t.Fatalf("sender = %s", sender)
	}
	if message.Body[1] != "gtk-theme" || message.Body[2].(dbus.Variant).Value() != "Singularity-3584e4-light" {
		t.Fatalf("body = %v", message.Body)
	}
	if received.Len() != 0 {
		t.Fatal("an unchanged value or a detached client was signalled")
	}
}

type hostSettingsPortal struct {
	values map[string]map[string]dbus.Variant
}

func (p hostSettingsPortal) ReadAll(namespaces []string) (map[string]map[string]dbus.Variant, *dbus.Error) {
	return p.values, nil
}

func TestProxyFollowsHostSettings(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon is not installed")
	}
	directory := t.TempDir()
	hostPath := filepath.Join(directory, "host.sock")
	host := exec.Command("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address=unix:path="+hostPath)
	host.Stdout = os.Stderr
	host.Stderr = os.Stderr
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = host.Process.Kill()
		_ = host.Wait()
	})
	waitForPath(t, hostPath)

	portal, err := dbus.Connect("unix:path=" + hostPath)
	if err != nil {
		t.Fatal(err)
	}
	defer portal.Close()
	service := hostSettingsPortal{values: map[string]map[string]dbus.Variant{
		interfaceNamespace:          {"gtk-theme": dbus.MakeVariant("Singularity-3584e4-dark"), "color-scheme": dbus.MakeVariant("prefer-dark")},
		"org.gnome.desktop.privacy": {"remember-recent-files": dbus.MakeVariant(true)},
	}}
	if err = portal.Export(service, portalObjectPath, settingsInterface); err != nil {
		t.Fatal(err)
	}
	if reply, err := portal.RequestName(portalDestination, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("request portal name: %v %v", reply, err)
	}

	proxyPath := filepath.Join(directory, "proxy.sock")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = Serve(ctx, Options{
			SocketPath:          proxyPath,
			UpstreamAddress:     "unix:path=" + hostPath,
			HostSettingsAddress: "unix:path=" + hostPath,
		})
	}()
	waitForPath(t, proxyPath)

	client, err := dbus.Connect("unix:path=" + proxyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var activatable []string
	if err = client.BusObject().Call("org.freedesktop.DBus.ListActivatableNames", 0).Store(&activatable); err != nil || len(activatable) != 2 || activatable[1] != portalDestination {
		t.Fatalf("toolkits cannot find the settings portal: %v %v", activatable, err)
	}
	settings := client.Object(portalDestination, portalObjectPath)
	deadline := time.Now().Add(3 * time.Second)
	var theme dbus.Variant
	for {
		if err = settings.Call(settingsInterface+".ReadOne", 0, interfaceNamespace, "gtk-theme").Store(&theme); err == nil && theme.Value() == "Singularity-3584e4-dark" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the host theme never reached the sandbox: %v %v", theme, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var all map[string]map[string]dbus.Variant
	if err = settings.Call(settingsInterface+".ReadAll", 0, []string{""}).Store(&all); err != nil {
		t.Fatal(err)
	}
	if _, found := all["org.gnome.desktop.privacy"]; found {
		t.Fatal("a host namespace outside the exposed settings reached the sandbox")
	}

	signals := make(chan *dbus.Signal, 4)
	client.Signal(signals)
	if err = client.AddMatchSignal(dbus.WithMatchInterface(settingsInterface), dbus.WithMatchMember("SettingChanged")); err != nil {
		t.Fatal(err)
	}
	if err = portal.Emit(portalObjectPath, settingsInterface+".SettingChanged", interfaceNamespace, "gtk-theme", dbus.MakeVariant("Singularity-e66100-light")); err != nil {
		t.Fatal(err)
	}
	if err = portal.Emit(portalObjectPath, settingsInterface+".SettingChanged", "org.gnome.desktop.privacy", "remember-recent-files", dbus.MakeVariant(false)); err != nil {
		t.Fatal(err)
	}
	select {
	case signal := <-signals:
		if signal.Sender != portal.Names()[0] || signal.Body[1] != "gtk-theme" || signal.Body[2].(dbus.Variant).Value() != "Singularity-e66100-light" {
			t.Fatalf("unexpected change %s %v", signal.Sender, signal.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the theme change never reached the sandbox")
	}
	select {
	case signal := <-signals:
		t.Fatalf("an unexposed or duplicated change reached the sandbox: %v", signal.Body)
	case <-time.After(300 * time.Millisecond):
	}
}
