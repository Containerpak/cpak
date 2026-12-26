/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package desktopbus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/mirkobrombin/cpak/pkg/desktopui"
	"github.com/mirkobrombin/cpak/pkg/logger"
	"github.com/mirkobrombin/cpak/pkg/systembroker"
	"github.com/mirkobrombin/cpak/pkg/types"
	"github.com/mirkobrombin/cpak/pkg/unixsocket"
)

const (
	portalDestination    = "org.freedesktop.portal.Desktop"
	bluezDestination     = "org.bluez"
	fileChooserInterface = "org.freedesktop.portal.FileChooser"
	networkInterface     = "org.freedesktop.portal.NetworkMonitor"
	settingsInterface    = "org.freedesktop.portal.Settings"
	requestInterface     = "org.freedesktop.portal.Request"
	portalObjectPath     = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	requestPathPrefix    = "/org/freedesktop/portal/desktop/request/cpak/"
	portalOwnerMatch     = "type='signal',sender='org.freedesktop.DBus',interface='org.freedesktop.DBus',member='NameOwnerChanged',path='/org/freedesktop/DBus',arg0='org.freedesktop.portal.Desktop'"
	networkMonitorMatch  = "type='signal',sender='org.freedesktop.portal.Desktop',interface='org.freedesktop.portal.NetworkMonitor',path='/org/freedesktop/portal/desktop'"
	maxPortalSelections  = 128
)

type Options struct {
	SocketPath       string
	UpstreamAddress  string
	BrokerSocketPath string
	BrokerToken      string
	FilePicker       bool
	NetworkMonitor   bool
	Bluetooth        bool
	// LoginSession is the logind session whose seat a desktop session may
	// control. Only logind is reachable, and only for this session.
	LoginSession string
	Policy       types.DBusPolicy
	PickFile     func(context.Context, systembroker.FilePickerRequest) (systembroker.FilePickerResult, error)

	// Portals makes the proxy the whole session bus of the sandbox instead
	// of a filter in front of the host bus, which is then never contacted.
	Portals bool
	// AppName names the application in the notifications it sends.
	AppName string
	// ColorScheme is the appearance setting the portal reports: 0 for no
	// preference, 1 for dark and 2 for light.
	ColorScheme uint32
	// Notifications and OpenURI enable the portal calls that reach the host
	// through the system broker.
	Notifications  bool
	OpenURI        bool
	Notify         func(context.Context, systembroker.NotificationRequest) error
	OpenURIHandler func(context.Context, systembroker.OpenURIRequest) error
	// ExecSocketPath is the container's command socket, through which the
	// Flatpak portal starts helper processes inside the same sandbox.
	ExecSocketPath string
	// IconTheme is the icon theme the settings portal reports.
	IconTheme           string
	DefaultIconTheme    string
	FontAntialiasing    string
	FontHinting         string
	FontRGBAOrder       string
	HostSettingsAddress string
}

type Proxy struct {
	options      Options
	portalSender string
	bluezSender  string
	loginSender  string
	mu           sync.Mutex
	requests     map[dbus.ObjectPath]context.CancelFunc
	settings     *settingsView
}

const maxServiceReplies = 4096

type serviceReplyKey struct {
	sender string
	serial uint32
}

type connectionState struct {
	mu               sync.RWMutex
	uniqueName       string
	helloSerial      uint32
	bluetoothReplies map[uint32]string
	serviceReplies   map[serviceReplyKey]struct{}
	trayNames        map[string]bool
}

func Serve(ctx context.Context, options Options) error {
	if err := validateOptions(options); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(options.SocketPath), 0700); err != nil {
		return fmt.Errorf("create desktop bus directory: %w", err)
	}
	if err := os.Remove(options.SocketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale desktop bus socket: %w", err)
	}
	listener, err := unixsocket.Listen("unix", options.SocketPath)
	if err != nil {
		return fmt.Errorf("listen for desktop bus: %w", err)
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(options.SocketPath)
	}()
	if err = os.Chmod(options.SocketPath, 0600); err != nil {
		return fmt.Errorf("restrict desktop bus socket: %w", err)
	}
	portalSender := portalDestination
	bluezSender := ""
	var portalWatcher *dbus.Conn
	var portalSignals chan *dbus.Signal
	var bluezWatcher *dbus.Conn
	var bluezSignals chan *dbus.Signal
	loginSender := ""
	var loginSignals chan *dbus.Signal
	switch {
	case options.Portals:
		portalSender = portalUniqueName
	case options.systemBus():
		if options.Bluetooth {
			bluezWatcher, bluezSignals, bluezSender, err = watchBusNameOwner(options.UpstreamAddress, bluezDestination)
			if err != nil {
				return fmt.Errorf("watch BlueZ owner: %w", err)
			}
			defer bluezWatcher.Close()
		}
		if options.LoginSession != "" {
			var loginWatcher *dbus.Conn
			loginWatcher, loginSignals, loginSender, err = watchBusNameOwner(options.UpstreamAddress, loginDestination)
			switch {
			case err == nil:
				defer loginWatcher.Close()
			case options.Bluetooth:
				logger.Printf("The login session runs without logind: %v", err)
				options.LoginSession = ""
			default:
				return fmt.Errorf("watch logind owner: %w", err)
			}
		}
	default:
		portalWatcher, portalSignals, portalSender, err = watchBusNameOwner(options.UpstreamAddress, portalDestination)
		if err != nil {
			return fmt.Errorf("watch desktop portal owner: %w", err)
		}
		defer portalWatcher.Close()
		if portalSender == "" {
			portalSender = portalDestination
		}
	}
	proxy := &Proxy{options: options, portalSender: portalSender, bluezSender: bluezSender, loginSender: loginSender, requests: map[dbus.ObjectPath]context.CancelFunc{}}
	serve := proxy.serveConnection
	proxy.settings = newSettingsView(options, proxy.currentPortalSender)
	if options.Portals {
		serve = newPortalBus(proxy).serveConnection
	}
	if !options.systemBus() {
		go proxy.settings.follow(ctx, options.HostSettingsAddress)
	}
	if portalWatcher != nil {
		go proxy.watchPortalOwner(ctx, portalSignals)
	}
	if bluezWatcher != nil {
		go proxy.watchBluezOwner(ctx, bluezSignals)
	}
	if loginSignals != nil {
		go proxy.watchLoginOwner(ctx, loginSignals)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-done:
		}
	}()
	defer close(done)
	var connections sync.WaitGroup
	defer connections.Wait()
	for {
		connection, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			if ctx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept desktop bus connection: %w", acceptErr)
		}
		connections.Add(1)
		go func() {
			defer connections.Done()
			serve(ctx, connection)
		}()
	}
}

func validateOptions(options Options) error {
	if !filepath.IsAbs(options.SocketPath) || options.UpstreamAddress == "" && !options.Portals {
		return errors.New("desktop bus socket and upstream address are required")
	}
	if options.Portals && options.systemBus() {
		return errors.New("the portal bus cannot carry the system bus proxy")
	}
	if options.LoginSession != "" && !ValidLoginSession(options.LoginSession) {
		return errors.New("login session identifier is invalid")
	}
	brokered := options.Notifications && options.Notify == nil || options.OpenURI && options.OpenURIHandler == nil
	if options.Portals && brokered && (!filepath.IsAbs(options.BrokerSocketPath) || len(options.BrokerToken) < 32) {
		return errors.New("desktop bus broker credentials are invalid")
	}
	if err := types.ValidateDBusPolicy(options.Policy); err != nil {
		return err
	}
	if options.systemBus() && (options.FilePicker || options.NetworkMonitor || options.Policy.Enabled()) {
		return errors.New("system bus proxy cannot carry session bus permissions")
	}
	if options.FilePicker && options.PickFile == nil && (!filepath.IsAbs(options.BrokerSocketPath) || len(options.BrokerToken) < 32) {
		return errors.New("desktop bus broker credentials are invalid")
	}
	return nil
}

func (p *Proxy) serveConnection(parent context.Context, raw *net.UnixConn) {
	defer raw.Close()
	if err := authenticateClient(raw); err != nil {
		return
	}
	upstream, err := dialUpstream(p.options.UpstreamAddress)
	if err != nil {
		return
	}
	defer upstream.Close()
	if err = authenticateUpstream(upstream); err != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	client := &serializedConn{UnixConn: raw}
	client.serial.Store(1 << 30)
	if !p.options.systemBus() {
		defer p.settings.attach(client)()
	}
	state := &connectionState{bluetoothReplies: map[uint32]string{}, serviceReplies: map[serviceReplyKey]struct{}{}}
	errorsChannel := make(chan error, 2)
	go func() {
		for {
			packet, readErr := readMessage(upstream)
			if readErr != nil {
				errorsChannel <- fmt.Errorf("read upstream bus: %w", readErr)
				return
			}
			message := packet.message
			state.observeUpstream(message)
			if !p.options.systemBus() {
				p.observePortalOwner(message)
			}
			if !p.upstreamMessageAllowed(state, message) {
				packet.closeFDs()
				continue
			}
			if writeErr := client.writePacket(packet); writeErr != nil {
				packet.closeFDs()
				errorsChannel <- fmt.Errorf("write client bus: %w", writeErr)
				return
			}
			packet.closeFDs()
		}
	}()
	go func() {
		for {
			packet, readErr := readMessage(raw)
			if readErr != nil {
				errorsChannel <- fmt.Errorf("read client bus: %w", readErr)
				return
			}
			state.observeClient(packet.message)
			if p.intercept(ctx, client, state, packet.message) {
				packet.closeFDs()
				continue
			}
			// The policy decision is made from parsed header fields. Rebuild that
			// header before forwarding it, while preserving the original body
			// because godbus cannot re-encode every valid typed empty array.
			writeErr := writeCanonicalPacket(upstream, packet)
			packet.closeFDs()
			if writeErr != nil {
				errorsChannel <- fmt.Errorf("write upstream bus: %w", writeErr)
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
	case connectionErr := <-errorsChannel:
		if !errors.Is(connectionErr, io.EOF) && !errors.Is(connectionErr, net.ErrClosed) {
			logger.Printf("Desktop bus connection closed: %v", connectionErr)
		}
	}
}

func dialUpstream(address string) (*net.UnixConn, error) {
	var lastErr error
	for _, candidate := range strings.Split(address, ";") {
		if !strings.HasPrefix(candidate, "unix:") {
			continue
		}
		parameters := strings.Split(strings.TrimPrefix(candidate, "unix:"), ",")
		for _, parameter := range parameters {
			pair := strings.SplitN(parameter, "=", 2)
			if len(pair) != 2 || pair[0] != "path" && pair[0] != "abstract" {
				continue
			}
			name, err := url.PathUnescape(pair[1])
			if err != nil {
				return nil, fmt.Errorf("decode desktop bus address: %w", err)
			}
			if pair[0] == "abstract" {
				name = "@" + name
			}
			connection, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: name, Net: "unix"})
			if err != nil {
				lastErr = err
				continue
			}
			return connection, nil
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("connect to desktop bus: %w", lastErr)
	}
	return nil, errors.New("desktop bus address is not a supported Unix socket")
}

func resolveBusNameOwner(address, name string) (string, error) {
	connection, err := dbus.Connect(address)
	if err != nil {
		return "", err
	}
	defer connection.Close()
	var owner string
	if err = connection.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, name).Store(&owner); err != nil {
		return "", err
	}
	if !strings.HasPrefix(owner, ":") {
		return "", errors.New("desktop portal owner is invalid")
	}
	return owner, nil
}

func watchBusNameOwner(address, name string) (*dbus.Conn, chan *dbus.Signal, string, error) {
	connection, err := dbus.Connect(address)
	if err != nil {
		return nil, nil, "", err
	}
	signals := make(chan *dbus.Signal, 1)
	connection.Signal(signals)
	if err = connection.AddMatchSignal(
		dbus.WithMatchSender("org.freedesktop.DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchObjectPath("/org/freedesktop/DBus"),
		dbus.WithMatchArg(0, name),
	); err != nil {
		connection.RemoveSignal(signals)
		connection.Close()
		return nil, nil, "", err
	}
	owner := ""
	if callErr := connection.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, name).Store(&owner); callErr != nil {
		if dbusErr, ok := callErr.(dbus.Error); !ok || dbusErr.Name != "org.freedesktop.DBus.Error.NameHasNoOwner" {
			connection.RemoveSignal(signals)
			connection.Close()
			return nil, nil, "", callErr
		}
	}
	return connection, signals, owner, nil
}

func (p *Proxy) intercept(ctx context.Context, client *serializedConn, state *connectionState, message *dbus.Message) bool {
	if p.options.systemBus() {
		return p.interceptSystemBus(client, state, message)
	}
	if state != nil && (message.Type == dbus.TypeMethodReply || message.Type == dbus.TypeError) {
		// The answer to a call this proxy let in. Matched by serial and by the
		// caller it is addressed to, so this carries nothing the client was not
		// asked for.
		replySerial, _ := headerValue[uint32](message, dbus.FieldReplySerial)
		destination, _ := headerValue[string](message, dbus.FieldDestination)
		if state.takeServiceReply(replySerial, destination) {
			return false
		}
	}
	if message.Type == dbus.TypeSignal && len(p.options.Policy.Own) > 0 {
		destination, _ := headerValue[string](message, dbus.FieldDestination)
		return destination != "" && !p.options.Policy.AllowsTalkTo(destination)
	}

	if message.Type != dbus.TypeMethodCall {
		// Default-deny used to cover method calls and nothing else, so a
		// confined client's signals, replies and errors went to the real
		// session bus carrying its unique name as sender. The policy is the
		// same for every type it can emit. There is nothing to answer a signal
		// with, so it is dropped rather than refused.
		return true
	}
	path, _ := headerValue[dbus.ObjectPath](message, dbus.FieldPath)
	interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
	member, _ := headerValue[string](message, dbus.FieldMember)
	destination, _ := headerValue[string](message, dbus.FieldDestination)
	if interfaceName == requestInterface && member == "Close" && p.hasRequest(path) {
		p.cancelRequest(path)
		_ = client.writeSyntheticMessage(methodReply(message, nil))
		return true
	}
	if p.options.FilePicker && p.portalDestination(destination) && path == portalObjectPath && interfaceName == fileChooserInterface && (member == "OpenFile" || member == "SaveFile") {
		request, err := decodeFileChooserCall(member, message.Body)
		if err != nil {
			_ = client.writeSyntheticMessage(methodError(message, "org.freedesktop.DBus.Error.InvalidArgs", err.Error()))
			return true
		}
		handle := state.requestPath(message)
		requestCtx, cancel := context.WithCancel(ctx)
		p.storeRequest(handle, cancel)
		if err = client.writeSyntheticMessage(methodReply(message, []any{handle})); err != nil {
			p.cancelRequest(handle)
			return true
		}
		go p.pick(requestCtx, client, handle, state.clientName(), request)
		return true
	}
	if p.portalDestination(destination) && path == portalObjectPath && interfaceName == settingsInterface {
		body, errorName, detail := p.settings.answer(message, member)
		reply := methodReply(message, body)
		if errorName != "" {
			reply = methodError(message, errorName, detail)
		}
		if sender := p.currentPortalSender(); sender != "" {
			reply.Headers[dbus.FieldSender] = dbus.MakeVariant(sender)
		}
		_ = client.writeSyntheticMessage(reply)
		return true
	}
	if destination == "org.freedesktop.DBus" && path == dbus.ObjectPath("/org/freedesktop/DBus") && interfaceName == "org.freedesktop.DBus" && member == "ListActivatableNames" && !policyBusCallAllowed(p.options.Policy, destination, path, interfaceName, member, message.Body) {
		_ = client.writeSyntheticMessage(methodReply(message, []any{[]string{"org.freedesktop.DBus", portalDestination}}))
		return true
	}
	if restrictedBusMatchCall(destination, path, interfaceName, member) {
		if p.options.NetworkMonitor && networkMonitorMatchCallAllowed(member, message.Body) {
			return false
		}
		_ = client.writeSyntheticMessage(methodReply(message, nil))
		return true
	}
	if restrictedBusCallAllowed(destination, p.currentPortalSender(), path, interfaceName, member, message.Body, p.options.NetworkMonitor) {
		return false
	}
	if policyBusCallAllowed(p.options.Policy, destination, path, interfaceName, member, message.Body) &&
		(!p.options.Policy.AllowsOwn(types.StatusNotifierItemRule) ||
			statusNotifierCallAllowed(state, destination, path, interfaceName, member, message.Body)) {
		return false
	}
	if destination != "" && destination != "org.freedesktop.DBus" {
		_ = client.writeSyntheticMessage(methodError(message, "org.freedesktop.DBus.Error.ServiceUnknown", "service is not available in this cpak"))
	} else {
		_ = client.writeSyntheticMessage(methodError(message, "org.freedesktop.DBus.Error.AccessDenied", "session bus access is not permitted"))
	}
	return true
}

func (p *Proxy) interceptSystemBus(client *serializedConn, state *connectionState, message *dbus.Message) bool {
	if message.Type == dbus.TypeMethodReply || message.Type == dbus.TypeError {
		replySerial, _ := headerValue[uint32](message, dbus.FieldReplySerial)
		destination, _ := headerValue[string](message, dbus.FieldDestination)
		return !state.takeBluetoothReply(replySerial, destination)
	}
	if message.Type == dbus.TypeSignal {
		interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
		if interfaceName != "org.freedesktop.DBus.Properties" && interfaceName != "org.freedesktop.DBus.ObjectManager" && !strings.HasPrefix(interfaceName, "org.bluez.") {
			return true
		}
		owner := p.currentBluezSender()
		if owner == "" {
			return true
		}
		message.Headers[dbus.FieldDestination] = dbus.MakeVariant(owner)
		return false
	}
	if message.Type != dbus.TypeMethodCall {
		return true
	}
	path, _ := headerValue[dbus.ObjectPath](message, dbus.FieldPath)
	interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
	member, _ := headerValue[string](message, dbus.FieldMember)
	destination, _ := headerValue[string](message, dbus.FieldDestination)
	if p.options.Bluetooth && bluetoothBusCallAllowed(destination, path, interfaceName, member, message.Body, p.currentBluezSender()) {
		return false
	}
	if p.options.LoginSession != "" && loginBusCallAllowed(p.options.LoginSession, p.currentLoginSender(), destination, path, interfaceName, member, message.Body) {
		return false
	}
	if destination != "" && destination != "org.freedesktop.DBus" {
		_ = client.writeSyntheticMessage(methodError(message, "org.freedesktop.DBus.Error.ServiceUnknown", "service is not available in this cpak"))
	} else {
		_ = client.writeSyntheticMessage(methodError(message, "org.freedesktop.DBus.Error.AccessDenied", "system bus access is not permitted"))
	}
	return true
}

func bluetoothBusCallAllowed(destination string, path dbus.ObjectPath, interfaceName, member string, body []any, bluezSender string) bool {
	if destination == bluezDestination || bluezSender != "" && destination == bluezSender {
		return true
	}
	if destination != "org.freedesktop.DBus" || path != dbus.ObjectPath("/org/freedesktop/DBus") || interfaceName != "org.freedesktop.DBus" {
		return false
	}
	switch member {
	case "Hello", "GetId", "AddMatch", "RemoveMatch":
		return true
	case "GetNameOwner", "NameHasOwner":
		return len(body) == 1 && body[0] == bluezDestination
	case "StartServiceByName":
		return len(body) == 2 && body[0] == bluezDestination
	default:
		return false
	}
}

func restrictedBusMatchCall(destination string, path dbus.ObjectPath, interfaceName, member string) bool {
	return destination == "org.freedesktop.DBus" && path == dbus.ObjectPath("/org/freedesktop/DBus") && interfaceName == "org.freedesktop.DBus" && (member == "AddMatch" || member == "RemoveMatch")
}

func networkMonitorMatchCallAllowed(member string, body []any) bool {
	if member != "AddMatch" && member != "RemoveMatch" || len(body) != 1 {
		return false
	}
	rule, ok := body[0].(string)
	return ok && (rule == portalOwnerMatch || rule == networkMonitorMatch)
}

func restrictedBusCallAllowed(destination, portalSender string, path dbus.ObjectPath, interfaceName, member string, body []any, networkMonitor bool) bool {
	if destination == "org.freedesktop.DBus" && path == dbus.ObjectPath("/org/freedesktop/DBus") && interfaceName == "org.freedesktop.DBus" {
		switch member {
		case "Hello", "GetId":
			return true
		case "GetNameOwner", "NameHasOwner":
			return len(body) == 1 && body[0] == portalDestination
		case "StartServiceByName":
			if len(body) != 2 || body[0] != portalDestination {
				return false
			}
			_, ok := body[1].(uint32)
			return ok
		}
	}
	if destination != portalDestination && (portalSender == "" || destination != portalSender) || path != portalObjectPath {
		return false
	}
	switch interfaceName {
	case networkInterface:
		return networkMonitor && networkMonitorCallAllowed(member, body)
	case "org.freedesktop.DBus.Properties":
		return member == "Get" || member == "GetAll"
	case "org.freedesktop.DBus.Introspectable":
		return member == "Introspect"
	case "org.freedesktop.DBus.Peer":
		return member == "Ping" || member == "GetMachineId"
	}
	return false
}

func networkMonitorCallAllowed(member string, body []any) bool {
	switch member {
	case "GetAvailable", "GetMetered", "GetConnectivity", "GetStatus":
		return len(body) == 0
	case "CanReach":
		if len(body) != 2 {
			return false
		}
		_, hostname := body[0].(string)
		_, port := body[1].(uint32)
		return hostname && port
	default:
		return false
	}
}

func (p *Proxy) portalDestination(destination string) bool {
	owner := p.currentPortalSender()
	return destination == portalDestination || owner != "" && destination == owner
}

func statusNotifierCallAllowed(state *connectionState, destination string, path dbus.ObjectPath, interfaceName, member string, body []any) bool {
	if destination == "org.freedesktop.DBus" && interfaceName == destination && path == "/org/freedesktop/DBus" && member == "RequestName" && len(body) == 2 {
		name, _ := body[0].(string)
		if types.IsStatusNotifierItemName(name) {
			flags, ok := body[1].(uint32)
			return ok && flags&^uint32(dbus.NameFlagDoNotQueue) == 0
		}
	}
	if destination != "org.kde.StatusNotifierWatcher" && destination != "org.freedesktop.StatusNotifierWatcher" || path != "/StatusNotifierWatcher" {
		return true
	}
	if interfaceName == "org.freedesktop.DBus.Properties" && (member == "Get" || member == "GetAll") {
		return len(body) > 0 && body[0] == destination
	}
	if member == "RegisterStatusNotifierItem" && interfaceName == destination {
		if len(body) != 1 {
			return false
		}
		name, ok := body[0].(string)
		if !ok {
			return false
		}
		if strings.HasPrefix(name, "/") {
			return dbus.ObjectPath(name).IsValid()
		}
		if state == nil {
			return false
		}
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.trayNames[name]
	}
	return true
}

func policyBusCallAllowed(policy types.DBusPolicy, destination string, path dbus.ObjectPath, interfaceName, member string, body []any) bool {
	if destination == "org.freedesktop.DBus" && path == dbus.ObjectPath("/org/freedesktop/DBus") && interfaceName == "org.freedesktop.DBus" {
		if member == "RequestName" && len(body) == 2 {
			name, ok := body[0].(string)
			return ok && policy.AllowsOwn(name)
		}
		if (member == "ReleaseName" || member == "GetNameOwner" || member == "NameHasOwner") && len(body) == 1 {
			name, ok := body[0].(string)
			if !ok {
				return false
			}
			// Asking whether a name has an owner tells the client nothing it
			// could not learn by calling the name and reading the error, so a
			// talk grant already implies it, and refusing it breaks callers
			// that check before they call. Qt is one: it asks the daemon
			// whether org.kde.StatusNotifierWatcher has an owner and, on no,
			// builds no tray icon at all, so a granted talk to the watcher
			// could never be used.
			return policy.AllowsOwn(name) || member != "ReleaseName" && policy.AllowsTalkTo(name)
		}
	}
	return policy.AllowsCall(destination, string(path), interfaceName, member)
}

func restrictedUpstreamMessage(message *dbus.Message, policy types.DBusPolicy, networkMonitor bool, portalSender string) bool {
	if message.Type == dbus.TypeMethodReply || message.Type == dbus.TypeError {
		return true
	}
	if message.Type != dbus.TypeSignal {
		return false
	}
	path, _ := headerValue[dbus.ObjectPath](message, dbus.FieldPath)
	sender, _ := headerValue[string](message, dbus.FieldSender)
	interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
	member, _ := headerValue[string](message, dbus.FieldMember)
	if networkMonitor && portalSender != "" && sender == portalSender && path == portalObjectPath && interfaceName == networkInterface && member == "changed" {
		return true
	}
	if networkMonitor && sender == "org.freedesktop.DBus" && path == dbus.ObjectPath("/org/freedesktop/DBus") && interfaceName == "org.freedesktop.DBus" && member == "NameOwnerChanged" {
		return len(message.Body) == 3 && message.Body[0] == portalDestination
	}
	if interfaceName != "org.freedesktop.DBus" || member != "NameAcquired" && member != "NameLost" || len(message.Body) != 1 {
		return false
	}
	name, ok := message.Body[0].(string)
	return ok && (strings.HasPrefix(name, ":") || policy.AllowsOwn(name))
}

// Whether an inbound call is one the application asked to receive.
//
// Owning a bus name is the manifest saying the application publishes a
// service, and a service exists to be called: a StatusNotifierItem is read
// back by the tray host, an MPRIS player is read by the shell, a menu is read
// by whatever draws it. Each of those is a method call travelling INTO the
// sandbox, and dropping them leaves the application registered and mute:
// a tray icon that is listed by the watcher, draws blank and ignores clicks.
//
// So a call is forwarded when the policy owns at least one name and the call
// is addressed to this client: either a name it is allowed to own, or the
// unique name the bus gave it, which is how a peer addresses a connection it
// learned about by being handed it. Nothing else changes; a client owning
// nothing still receives no calls at all.
func (p *Proxy) inboundServiceCallAllowed(state *connectionState, message *dbus.Message) bool {
	if state == nil || len(p.options.Policy.Own) == 0 {
		return false
	}
	destination, _ := headerValue[string](message, dbus.FieldDestination)
	if destination == "" {
		return false
	}
	if p.options.Policy.AllowsOwn(destination) {
		return true
	}
	client := state.clientName()
	return client != "" && destination == client
}

func (p *Proxy) upstreamMessageAllowed(state *connectionState, message *dbus.Message) bool {
	if !p.options.systemBus() {
		if message.Type == dbus.TypeMethodCall && p.inboundServiceCallAllowed(state, message) {
			if message.Flags&dbus.FlagNoReplyExpected != 0 {
				return true
			}
			sender, _ := headerValue[string](message, dbus.FieldSender)
			return state.allowServiceReply(message.Serial(), sender)
		}
		return restrictedUpstreamMessage(message, p.options.Policy, p.options.NetworkMonitor, p.currentPortalSender())
	}
	sender, _ := headerValue[string](message, dbus.FieldSender)
	if p.isLoginSender(sender) {
		return message.Type != dbus.TypeMethodCall
	}
	if message.Type == dbus.TypeMethodReply || message.Type == dbus.TypeError {
		return sender == "org.freedesktop.DBus" || p.isBluezSender(sender)
	}
	if !p.isBluezSender(sender) {
		if message.Type != dbus.TypeSignal || sender != "org.freedesktop.DBus" {
			return false
		}
		interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
		member, _ := headerValue[string](message, dbus.FieldMember)
		if interfaceName != "org.freedesktop.DBus" {
			return false
		}
		if member == "NameAcquired" || member == "NameLost" {
			return true
		}
		return member == "NameOwnerChanged" && len(message.Body) == 3 &&
			(p.options.Bluetooth && message.Body[0] == bluezDestination || p.options.LoginSession != "" && message.Body[0] == loginDestination)
	}
	if message.Type == dbus.TypeSignal {
		return true
	}
	if message.Type != dbus.TypeMethodCall {
		return false
	}
	destination, _ := headerValue[string](message, dbus.FieldDestination)
	if destination != state.clientName() {
		return false
	}
	state.allowBluetoothReply(message.Serial(), sender)
	return true
}

func (p *Proxy) observePortalOwner(message *dbus.Message) {
	if message.Type != dbus.TypeSignal || len(message.Body) != 3 || message.Body[0] != portalDestination {
		return
	}
	sender, _ := headerValue[string](message, dbus.FieldSender)
	path, _ := headerValue[dbus.ObjectPath](message, dbus.FieldPath)
	interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
	member, _ := headerValue[string](message, dbus.FieldMember)
	if sender != "org.freedesktop.DBus" || path != dbus.ObjectPath("/org/freedesktop/DBus") || interfaceName != "org.freedesktop.DBus" || member != "NameOwnerChanged" {
		return
	}
	owner, ok := message.Body[2].(string)
	if !ok {
		return
	}
	p.mu.Lock()
	p.portalSender = owner
	p.mu.Unlock()
}

func (p *Proxy) currentPortalSender() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.portalSender
}

func (p *Proxy) watchPortalOwner(ctx context.Context, signals <-chan *dbus.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case signal, open := <-signals:
			if !open {
				return
			}
			if signal == nil || len(signal.Body) != 3 || signal.Body[0] != portalDestination {
				continue
			}
			owner, ok := signal.Body[2].(string)
			if !ok {
				continue
			}
			if owner == "" {
				owner = portalDestination
			}
			p.mu.Lock()
			p.portalSender = owner
			p.mu.Unlock()
		}
	}
}

func (p *Proxy) watchBluezOwner(ctx context.Context, signals <-chan *dbus.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case signal, open := <-signals:
			if !open {
				return
			}
			if signal == nil || len(signal.Body) != 3 || signal.Body[0] != bluezDestination {
				continue
			}
			owner, ok := signal.Body[2].(string)
			if !ok {
				continue
			}
			p.mu.Lock()
			p.bluezSender = owner
			p.mu.Unlock()
		}
	}
}

func (p *Proxy) currentBluezSender() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bluezSender
}

func (p *Proxy) isBluezSender(sender string) bool {
	if !p.options.Bluetooth {
		return false
	}
	owner := p.currentBluezSender()
	if owner != "" && sender == owner {
		return true
	}
	if !strings.HasPrefix(sender, ":") {
		return false
	}
	owner, err := resolveBusNameOwner(p.options.UpstreamAddress, bluezDestination)
	if err != nil || sender != owner {
		return false
	}
	p.mu.Lock()
	p.bluezSender = owner
	p.mu.Unlock()
	return true
}

func (s *connectionState) observeClient(message *dbus.Message) {
	if message.Type != dbus.TypeMethodCall {
		return
	}
	destination, _ := headerValue[string](message, dbus.FieldDestination)
	interfaceName, _ := headerValue[string](message, dbus.FieldInterface)
	member, _ := headerValue[string](message, dbus.FieldMember)
	if destination == "org.freedesktop.DBus" && interfaceName == "org.freedesktop.DBus" && member == "Hello" {
		s.mu.Lock()
		s.helloSerial = message.Serial()
		s.mu.Unlock()
	}
}

func (s *connectionState) observeUpstream(message *dbus.Message) {
	if message.Type == dbus.TypeSignal && len(message.Body) == 1 {
		sender, _ := headerValue[string](message, dbus.FieldSender)
		iface, _ := headerValue[string](message, dbus.FieldInterface)
		path, _ := headerValue[dbus.ObjectPath](message, dbus.FieldPath)
		member, _ := headerValue[string](message, dbus.FieldMember)
		name, _ := message.Body[0].(string)
		if sender == "org.freedesktop.DBus" && iface == sender && path == "/org/freedesktop/DBus" &&
			types.IsStatusNotifierItemName(name) {
			s.mu.Lock()
			switch member {
			case "NameAcquired":
				if s.trayNames == nil {
					s.trayNames = make(map[string]bool)
				}
				s.trayNames[name] = true
			case "NameLost":
				delete(s.trayNames, name)
			}
			s.mu.Unlock()
		}
		return
	}
	if message.Type != dbus.TypeMethodReply || len(message.Body) != 1 {
		return
	}
	replySerial, _ := headerValue[uint32](message, dbus.FieldReplySerial)
	name, ok := message.Body[0].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok && replySerial == s.helloSerial && strings.HasPrefix(name, ":") {
		s.uniqueName = name
	}
}

func (s *connectionState) requestPath(message *dbus.Message) dbus.ObjectPath {
	token := ""
	if len(message.Body) == 3 {
		if options, ok := message.Body[2].(map[string]dbus.Variant); ok {
			token, _ = variantValue[string](options, "handle_token")
		}
	}
	s.mu.RLock()
	name := s.uniqueName
	s.mu.RUnlock()
	if validHandlePart(token) && strings.HasPrefix(name, ":") {
		sender := strings.NewReplacer(":", "", ".", "_").Replace(name)
		if validHandlePart(sender) {
			return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
		}
	}
	return dbus.ObjectPath(fmt.Sprintf("%s%x", requestPathPrefix, message.Serial()))
}

func (s *connectionState) clientName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.uniqueName
}

// Each caller has its own serial sequence. Only an answer to a forwarded
// call may travel back through the proxy, and only once.
func (s *connectionState) allowServiceReply(serial uint32, sender string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sender == "" || len(s.serviceReplies) >= maxServiceReplies {
		return false
	}
	if s.serviceReplies == nil {
		s.serviceReplies = make(map[serviceReplyKey]struct{})
	}
	s.serviceReplies[serviceReplyKey{sender: sender, serial: serial}] = struct{}{}
	return true
}

func (s *connectionState) takeServiceReply(serial uint32, destination string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := serviceReplyKey{sender: destination, serial: serial}
	_, ok := s.serviceReplies[key]
	delete(s.serviceReplies, key)
	return ok
}

func (s *connectionState) allowBluetoothReply(serial uint32, sender string) {
	s.mu.Lock()
	s.bluetoothReplies[serial] = sender
	s.mu.Unlock()
}

func (s *connectionState) takeBluetoothReply(serial uint32, destination string) bool {
	s.mu.Lock()
	expected := s.bluetoothReplies[serial]
	delete(s.bluetoothReplies, serial)
	s.mu.Unlock()
	return expected != "" && destination == expected
}

func validHandlePart(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if char != '_' && (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func (p *Proxy) pick(ctx context.Context, client *serializedConn, handle dbus.ObjectPath, destination string, request systembroker.FilePickerRequest) {
	defer p.finishRequest(handle)
	pickFile := p.options.PickFile
	if pickFile == nil {
		broker := systembroker.Client{SocketPath: p.options.BrokerSocketPath, Token: p.options.BrokerToken}
		pickFile = broker.FilePicker
	}
	result, err := pickFile(ctx, request)
	response := uint32(0)
	values := map[string]dbus.Variant{}
	if err != nil {
		logger.Printf("File picker failed: %v", err)
		response = 2
		if errors.Is(ctx.Err(), context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "cancel") {
			response = 1
		}
	} else {
		if len(result.Paths) == 0 && result.Path != "" {
			result.Paths = []string{result.Path}
		}
		if len(result.Paths) == 0 || len(result.Paths) > maxPortalSelections {
			response = 2
			result.Paths = nil
		}
		uris := make([]string, 0, len(result.Paths))
		for _, path := range result.Paths {
			uris = append(uris, (&url.URL{Scheme: "file", Path: path}).String())
		}
		values["uris"] = dbus.MakeVariant(uris)
		values["writable"] = dbus.MakeVariant(result.Access == "read-write")
	}
	_ = client.writeSyntheticMessage(responseSignal(handle, p.currentPortalSender(), destination, response, values))
}

func decodeFileChooserCall(member string, body []any) (systembroker.FilePickerRequest, error) {
	if len(body) != 3 {
		return systembroker.FilePickerRequest{}, errors.New("file chooser expects parent, title and options")
	}
	parent, ok := body[0].(string)
	if !ok {
		return systembroker.FilePickerRequest{}, errors.New("file chooser parent is invalid")
	}
	title, ok := body[1].(string)
	if !ok {
		return systembroker.FilePickerRequest{}, errors.New("file chooser title is invalid")
	}
	options, ok := body[2].(map[string]dbus.Variant)
	if !ok {
		return systembroker.FilePickerRequest{}, errors.New("file chooser options are invalid")
	}
	request := systembroker.FilePickerRequest{Mode: desktopui.PickerOpenFile, ParentWindow: parent, Title: title}
	if member == "SaveFile" {
		request.Mode = desktopui.PickerSaveFile
	}
	request.AcceptLabel, _ = variantValue[string](options, "accept_label")
	request.SuggestedName, _ = variantValue[string](options, "current_name")
	if currentFolder, found := options["current_folder"]; found {
		request.CurrentFolder = decodePortalPath(currentFolder.Value())
	}
	request.Multiple, _ = variantValue[bool](options, "multiple")
	directory, _ := variantValue[bool](options, "directory")
	if directory {
		request.Mode = desktopui.PickerOpenFolder
		request.Multiple = false
	}
	if filters, found := options["filters"]; found {
		request.Filters = decodeFilters(filters.Value())
	}
	if len(request.Filters) > 32 {
		return systembroker.FilePickerRequest{}, errors.New("file chooser has too many filters")
	}
	return request, nil
}

func decodePortalPath(value any) string {
	encoded, ok := value.([]byte)
	if !ok || len(encoded) == 0 || encoded[len(encoded)-1] != 0 {
		return ""
	}
	path := string(encoded[:len(encoded)-1])
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, '\x00') {
		return ""
	}
	return path
}

type decodedFilter struct {
	Name  string
	Rules []decodedFilterRule
}

type decodedFilterRule struct {
	Kind    uint32
	Pattern string
}

func decodeFilters(value any) []systembroker.FilePickerFilter {
	decoded := []decodedFilter{}
	if err := dbus.Store([]any{value}, &decoded); err != nil {
		return nil
	}
	filters := make([]systembroker.FilePickerFilter, 0, len(decoded))
	for _, filter := range decoded {
		current := systembroker.FilePickerFilter{Name: filter.Name}
		for _, rule := range filter.Rules {
			switch rule.Kind {
			case 0:
				current.Patterns = append(current.Patterns, rule.Pattern)
			case 1:
				current.MIMETypes = append(current.MIMETypes, rule.Pattern)
			}
		}
		if len(current.Patterns)+len(current.MIMETypes) > 0 {
			filters = append(filters, current)
		}
	}
	return filters
}

func methodReply(call *dbus.Message, body []any) *dbus.Message {
	headers := map[dbus.HeaderField]dbus.Variant{
		dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
	}
	if len(body) > 0 {
		headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(body...))
	}
	return &dbus.Message{Type: dbus.TypeMethodReply, Headers: headers, Body: body}
}

func methodError(call *dbus.Message, name, detail string) *dbus.Message {
	return &dbus.Message{
		Type: dbus.TypeError,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldErrorName:   dbus.MakeVariant(name),
			dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(detail)),
		},
		Body: []any{detail},
	}
}

func responseSignal(path dbus.ObjectPath, sender, destination string, response uint32, values map[string]dbus.Variant) *dbus.Message {
	return &dbus.Message{
		Type: dbus.TypeSignal,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldPath:        dbus.MakeVariant(path),
			dbus.FieldInterface:   dbus.MakeVariant(requestInterface),
			dbus.FieldMember:      dbus.MakeVariant("Response"),
			dbus.FieldSender:      dbus.MakeVariant(sender),
			dbus.FieldDestination: dbus.MakeVariant(destination),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(response, values)),
		},
		Body: []any{response, values},
	}
}

func headerValue[T any](message *dbus.Message, field dbus.HeaderField) (T, bool) {
	var zero T
	variant, found := message.Headers[field]
	if !found {
		return zero, false
	}
	value, ok := variant.Value().(T)
	return value, ok
}

func variantValue[T any](values map[string]dbus.Variant, key string) (T, bool) {
	var zero T
	variant, found := values[key]
	if !found {
		return zero, false
	}
	value, ok := variant.Value().(T)
	return value, ok
}

func (p *Proxy) storeRequest(path dbus.ObjectPath, cancel context.CancelFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests[path] = cancel
}

func (p *Proxy) hasRequest(path dbus.ObjectPath) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, found := p.requests[path]
	return found
}

func (p *Proxy) cancelRequest(path dbus.ObjectPath) {
	p.mu.Lock()
	cancel := p.requests[path]
	delete(p.requests, path)
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (p *Proxy) finishRequest(path dbus.ObjectPath) {
	p.mu.Lock()
	delete(p.requests, path)
	p.mu.Unlock()
}
