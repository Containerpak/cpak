/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/mirkobrombin/cpak/pkg/types"
)

type serviceCall struct {
	sender dbus.Sender
	serial uint32
}

type echoService struct {
	calls chan serviceCall
	reply chan struct{}
}

func (s *echoService) Echo(sender dbus.Sender, message dbus.Message, value string) (string, *dbus.Error) {
	s.calls <- serviceCall{sender: sender, serial: message.Serial()}
	<-s.reply
	return value, nil
}

func TestServiceRepliesWithTwoBusCallers(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon is not installed")
	}
	directory := t.TempDir()
	upstreamPath := filepath.Join(directory, "bus.sock")
	upstream := exec.Command("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address=unix:path="+upstreamPath)
	if err := upstream.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstream.Process.Kill(); _ = upstream.Wait() })
	waitForPath(t, upstreamPath)
	proxyPath := filepath.Join(directory, "proxy.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_ = Serve(ctx, Options{SocketPath: proxyPath, UpstreamAddress: "unix:path=" + upstreamPath,
			Policy: types.DBusPolicy{Own: []string{"org.example.CpakService"}},
		})
	}()
	waitForPath(t, proxyPath)
	service, err := dbus.Connect("unix:path="+proxyPath, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	handler := &echoService{calls: make(chan serviceCall, 2), reply: make(chan struct{})}
	defer close(handler.reply)
	if err := service.Export(handler, "/Service", "org.example.CpakService"); err != nil {
		t.Fatal(err)
	}
	if reply, err := service.RequestName("org.example.CpakService", dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("request declared service name: %v %v", reply, err)
	}
	watcher, err := dbus.Connect("unix:path="+upstreamPath, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if _, err := watcher.RequestName("org.example.Unrelated", dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	signals := make(chan *dbus.Signal, 2)
	watcher.Signal(signals)
	if err := watcher.AddMatchSignal(dbus.WithMatchInterface("org.example.CpakService")); err != nil {
		t.Fatal(err)
	}
	message := &dbus.Message{Type: dbus.TypeSignal, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:        dbus.MakeVariant(dbus.ObjectPath("/Service")),
		dbus.FieldInterface:   dbus.MakeVariant("org.example.CpakService"),
		dbus.FieldMember:      dbus.MakeVariant("Changed"),
		dbus.FieldDestination: dbus.MakeVariant("org.example.Unrelated"),
		dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf("forbidden")),
	}, Body: []any{"forbidden"}}
	if call := <-service.Send(message, make(chan *dbus.Call, 1)).Done; call.Err != nil {
		t.Fatal(call.Err)
	}
	if err := service.Emit("/Service", "org.example.CpakService.Changed", "broadcast"); err != nil {
		t.Fatal(err)
	}
	select {
	case signal := <-signals:
		if len(signal.Body) != 1 || signal.Body[0] != "broadcast" {
			t.Fatalf("a directed signal reached an undeclared destination: %+v", signal)
		}
	case <-ctx.Done():
		t.Fatal("the service broadcast did not reach the watcher")
	}
	type result struct {
		value string
		err   error
	}
	results := make(chan result, 2)
	for _, value := range []string{"first", "second"} {
		client, err := dbus.Connect("unix:path="+upstreamPath, dbus.WithContext(ctx))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		go func(value string) {
			var returned string
			err := client.Object("org.example.CpakService", "/Service").CallWithContext(ctx, "org.example.CpakService.Echo", 0, value).Store(&returned)
			results <- result{value: returned, err: err}
		}(value)
	}
	var calls []serviceCall
	for len(calls) < 2 {
		select {
		case call := <-handler.calls:
			calls = append(calls, call)
		case <-ctx.Done():
			t.Fatal("both callers did not reach the published service")
		}
	}
	if calls[0].serial != calls[1].serial || calls[0].sender == calls[1].sender {
		t.Fatalf("fixture did not produce independent callers with the same serial: %+v", calls)
	}
	handler.reply <- struct{}{}
	handler.reply <- struct{}{}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatal(result.err)
			}
			seen[result.value] = true
		case <-ctx.Done():
			t.Fatal("a caller did not receive its reply")
		}
	}
	if !seen["first"] || !seen["second"] {
		t.Fatalf("unexpected replies: %v", seen)
	}
}

type statusNotifierWatcher struct {
	registered chan string
}

func (w statusNotifierWatcher) RegisterStatusNotifierItem(name string) *dbus.Error {
	w.registered <- name
	return nil
}

func TestFlatpakTrayItemCanRegisterAndReceiveCalls(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon is not installed")
	}
	directory, err := os.MkdirTemp("", "sni-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	busPath := filepath.Join(directory, "bus.sock")
	address := "unix:path=" + busPath
	daemon := exec.Command("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address="+address)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	waitForPath(t, busPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	const watcherName = "org.kde.StatusNotifierWatcher"
	const watcherPath = "/StatusNotifierWatcher"
	watcher := statusNotifierWatcher{registered: make(chan string, 2)}
	if err := host.Export(watcher, watcherPath, watcherName); err != nil {
		t.Fatal(err)
	}
	if reply, err := host.RequestName(watcherName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("watcher name: %v %v", reply, err)
	}

	proxyPath := filepath.Join(directory, "proxy.sock")
	go func() {
		_ = Serve(ctx, Options{SocketPath: proxyPath, UpstreamAddress: address, Policy: types.DBusPolicy{
			Own: []string{types.StatusNotifierItemRule},
			Talk: []types.DBusCallGrant{{
				Name: watcherName, Path: watcherPath, Interface: watcherName, Members: []string{"RegisterStatusNotifierItem"},
			}},
		}})
	}()
	waitForPath(t, proxyPath)
	item, err := dbus.Connect("unix:path="+proxyPath, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer item.Close()
	register := func(name string) error {
		return item.Object(watcherName, watcherPath).CallWithContext(ctx, watcherName+".RegisterStatusNotifierItem", 0, name).Err
	}
	const itemName = "org.kde.StatusNotifierItem-123-1"
	if err := register(itemName); err == nil {
		t.Fatal("registration accepted an unowned item")
	}
	if _, err := item.RequestName(watcherName, dbus.NameFlagDoNotQueue); err == nil {
		t.Fatal("tray client could request the watcher name")
	}
	if _, err := item.RequestName(itemName, dbus.NameFlagReplaceExisting); err == nil {
		t.Fatal("tray client may replace another item's owner")
	}
	signals := make(chan *dbus.Signal, 8)
	item.Signal(signals)
	if reply, err := item.RequestName(itemName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("item name: %v %v", reply, err)
	}
	for signal := nextSignal(t, signals, "org.freedesktop.DBus.NameAcquired"); signal.Body[0] != itemName; {
		signal = nextSignal(t, signals, "org.freedesktop.DBus.NameAcquired")
	}
	if err := register(itemName); err != nil {
		t.Fatal(err)
	}
	if name := <-watcher.registered; name != itemName {
		t.Fatalf("watcher registered %q", name)
	}

	handler := &echoService{calls: make(chan serviceCall, 1), reply: make(chan struct{})}
	close(handler.reply)
	if err := item.Export(handler, "/StatusNotifierItem", "org.kde.StatusNotifierItem"); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := host.Object(itemName, "/StatusNotifierItem").CallWithContext(ctx, "org.kde.StatusNotifierItem.Echo", 0, "tray").Store(&value); err != nil || value != "tray" {
		t.Fatalf("callback through tray item: %q %v", value, err)
	}
	if _, err := item.ReleaseName(itemName); err != nil {
		t.Fatal(err)
	}
	for signal := nextSignal(t, signals, "org.freedesktop.DBus.NameLost"); signal.Body[0] != itemName; {
		signal = nextSignal(t, signals, "org.freedesktop.DBus.NameLost")
	}
	if err := register(itemName); err == nil {
		t.Fatal("registration accepted a released name")
	}
	if err := item.Object(watcherName, watcherPath).CallWithContext(ctx, watcherName+".RegisterStatusNotifierHost", 0, itemName).Err; err == nil {
		t.Fatal("item can register a tray host")
	}
}
