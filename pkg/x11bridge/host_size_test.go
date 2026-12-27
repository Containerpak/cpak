/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package x11bridge

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
)

func TestWindowsFollowTheHostSize(t *testing.T) {
	display := os.Getenv("CPAK_TEST_RANDR_DISPLAY")
	if display == "" {
		t.Skip("requires a dedicated RandR display")
	}
	connect := func() *xgb.Conn {
		c, err := xgb.NewConnDisplay(display)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	nested, host, client := connect(), connect(), connect()
	defer client.Close()
	defer host.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(done)
		if err := Run(ctx, Options{
			Nested: nested, ServerAlive: func() bool { return true }, StopContainer: func() {},
			Ready: func() error { close(ready); return nil },
		}); err != nil {
			t.Error(err)
		}
	}()
	defer func() { cancel(); <-done; nested.Close() }()
	select {
	case <-ready:
	case <-done:
		t.FailNow()
	}
	screen := xproto.Setup(client).DefaultScreen(client)
	if err := randr.Init(host); err != nil {
		t.Fatal(err)
	}
	size := func(d xproto.Drawable) [2]uint16 {
		g, err := xproto.GetGeometry(client, d).Reply()
		if err != nil {
			t.Fatal(err)
		}
		return [2]uint16{g.Width, g.Height}
	}
	open := func(width, height uint16) xproto.Window {
		window, err := xproto.NewWindowId(client)
		if err != nil {
			t.Fatal(err)
		}
		if err = xproto.CreateWindowChecked(client, screen.RootDepth, window, screen.Root, 0, 0, width, height, 0,
			xproto.WindowClassInputOutput, screen.RootVisual, 0, nil).Check(); err != nil {
			t.Fatal(err)
		}
		if err = xproto.MapWindowChecked(client, window).Check(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		return window
	}
	first, second := open(800, 600), open(800, 600)
	start := size(xproto.Drawable(screen.Root))
	if start != [2]uint16{800, 600} {
		t.Fatalf("root did not follow the first windows: %v", start)
	}

	// Applications choose the size until the host does.
	for _, wanted := range [][2]uint16{{1024, 768}, {800, 600}} {
		xproto.ConfigureWindow(client, second, xproto.ConfigWindowWidth|xproto.ConfigWindowHeight,
			[]uint32{uint32(wanted[0]), uint32(wanted[1])})
		client.Sync()
		time.Sleep(500 * time.Millisecond)
		if root := size(xproto.Drawable(screen.Root)); root != wanted {
			t.Fatalf("root did not follow the application: %v, expected %v", root, wanted)
		}
	}

	// The host changes the display size from outside the broker.
	outside := &broker{nested: &endpoint{connection: host, root: screen.Root}, randr: true}
	outside.resizeRoot(1280, 960)
	want := size(xproto.Drawable(screen.Root))
	if want == start {
		t.Fatalf("host size did not change: %v", want)
	}
	time.Sleep(500 * time.Millisecond)
	check := func(step string) {
		t.Helper()
		if root := size(xproto.Drawable(screen.Root)); root != want {
			t.Errorf("%s: root is %v, expected %v", step, root, want)
		}
		for index, window := range []xproto.Window{first, second} {
			if got := size(xproto.Drawable(window)); got != want {
				t.Errorf("%s: window %d is %v, expected %v", step, index+1, got, want)
			}
		}
	}
	check("after the host resize")

	// An application that insists on its previous size must not undo the host's choice.
	xproto.ConfigureWindow(client, second, xproto.ConfigWindowWidth|xproto.ConfigWindowHeight, []uint32{800, 600})
	client.Sync()
	time.Sleep(500 * time.Millisecond)
	check("after the application asked for its old size")
}
