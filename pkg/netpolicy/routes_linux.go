/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const minimumRouteLifetime = time.Hour

type Router struct {
	mu      sync.Mutex
	gateway net.IP
	device  string
	expiry  map[string]time.Time
	seq     uint32
}

func NewRouter(device string, gateway net.IP) *Router {
	return &Router{device: device, gateway: gateway.To4(), expiry: map[string]time.Time{}}
}

func (r *Router) Allow(ip net.IP, ttl uint32) {
	v4 := ip.To4()
	if v4 == nil {
		return
	}
	lifetime := time.Duration(ttl) * time.Second
	if lifetime < minimumRouteLifetime {
		lifetime = minimumRouteLifetime
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := v4.String()
	_, known := r.expiry[key]
	r.expiry[key] = time.Now().Add(lifetime)
	if !known {
		_ = r.route(unix.RTM_NEWROUTE, v4, 32, unix.NLM_F_CREATE|unix.NLM_F_REPLACE)
	}
}

func (r *Router) Expire(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, until := range r.expiry {
		if now.Before(until) {
			continue
		}
		delete(r.expiry, key)
		_ = r.route(unix.RTM_DELROUTE, net.ParseIP(key).To4(), 32, 0)
	}
}

func (r *Router) dropDefault() {
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.route(unix.RTM_DELROUTE, net.IPv4zero.To4(), 0, 0)
}

func (r *Router) restore() {
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.route(unix.RTM_DELROUTE, net.IPv4zero.To4(), 0, 0)
	for key := range r.expiry {
		_ = r.route(unix.RTM_NEWROUTE, net.ParseIP(key).To4(), 32, unix.NLM_F_CREATE|unix.NLM_F_REPLACE)
	}
}

func (r *Router) Watch(stop <-chan struct{}) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err = unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: unix.RTMGRP_IPV4_ROUTE | unix.RTMGRP_LINK}); err != nil {
		return err
	}
	tv := unix.NsecToTimeval(int64(time.Minute))
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
	r.restore()
	buffer := make([]byte, 16384)
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		n, _, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil && err != unix.EAGAIN && err != unix.EINTR {
			return err
		}
		switch Event(buffer[:max(n, 0)]) {
		case eventDefaultRoute:
			r.dropDefault()
		case eventLink:
			r.restore()
		}
		r.Expire(time.Now())
	}
}

const (
	eventNone = iota
	eventDefaultRoute
	eventLink
)

func Event(data []byte) int {
	result := eventNone
	for len(data) >= unix.SizeofNlMsghdr {
		length := int(binary.LittleEndian.Uint32(data))
		kind := binary.LittleEndian.Uint16(data[4:])
		if length < unix.SizeofNlMsghdr || length > len(data) {
			return result
		}
		switch kind {
		case unix.RTM_NEWLINK:
			result = eventLink
		case unix.RTM_NEWROUTE:
			if length >= unix.SizeofNlMsghdr+unix.SizeofRtMsg && data[unix.SizeofNlMsghdr+1] == 0 && result == eventNone {
				result = eventDefaultRoute
			}
		}
		data = data[(length+3)&^3:]
	}
	return result
}

func (r *Router) route(kind uint16, destination net.IP, prefix int, flags uint16) error {
	link, err := net.InterfaceByName(r.device)
	if err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	r.seq++
	message := routeMessage(kind, flags|unix.NLM_F_REQUEST|unix.NLM_F_ACK, r.seq, destination, prefix, r.gateway, link.Index)
	if err = unix.Sendto(fd, message, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	reply := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, reply, 0)
	if err != nil {
		return err
	}
	return ackError(reply[:n])
}

func attribute(kind uint16, value []byte) []byte {
	length := unix.SizeofRtAttr + len(value)
	out := make([]byte, (length+3)&^3)
	binary.LittleEndian.PutUint16(out[0:], uint16(length))
	binary.LittleEndian.PutUint16(out[2:], kind)
	copy(out[unix.SizeofRtAttr:], value)
	return out
}

func routeMessage(kind, flags uint16, seq uint32, destination net.IP, prefix int, gateway net.IP, index int) []byte {
	body := make([]byte, unix.SizeofRtMsg)
	rt := (*unix.RtMsg)(unsafe.Pointer(&body[0]))
	rt.Family = unix.AF_INET
	rt.Dst_len = uint8(prefix)
	rt.Table = unix.RT_TABLE_MAIN
	if kind == unix.RTM_NEWROUTE {
		rt.Protocol = unix.RTPROT_STATIC
		rt.Scope = unix.RT_SCOPE_UNIVERSE
		rt.Type = unix.RTN_UNICAST
	} else {
		rt.Scope = unix.RT_SCOPE_NOWHERE
	}
	if prefix > 0 {
		body = append(body, attribute(unix.RTA_DST, destination)...)
	}
	if kind == unix.RTM_NEWROUTE {
		body = append(body, attribute(unix.RTA_GATEWAY, gateway)...)
	}
	index32 := make([]byte, 4)
	binary.LittleEndian.PutUint32(index32, uint32(index))
	body = append(body, attribute(unix.RTA_OIF, index32)...)
	header := make([]byte, unix.SizeofNlMsghdr)
	binary.LittleEndian.PutUint32(header[0:], uint32(unix.SizeofNlMsghdr+len(body)))
	binary.LittleEndian.PutUint16(header[4:], kind)
	binary.LittleEndian.PutUint16(header[6:], flags)
	binary.LittleEndian.PutUint32(header[8:], seq)
	return append(header, body...)
}

func ackError(reply []byte) error {
	if len(reply) < unix.SizeofNlMsghdr+4 {
		return fmt.Errorf("short netlink reply")
	}
	if binary.LittleEndian.Uint16(reply[4:]) != unix.NLMSG_ERROR {
		return nil
	}
	code := int32(binary.LittleEndian.Uint32(reply[unix.SizeofNlMsghdr:]))
	if code == 0 {
		return nil
	}
	return unix.Errno(-code)
}

func LoopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	request, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err = unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, request); err != nil {
		return err
	}
	request.SetUint16(request.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, request)
}
