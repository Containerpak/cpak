/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"fmt"
	"net"
)

const (
	slirpDevice   = "tap0"
	slirpGateway  = "10.0.2.2"
	slirpResolver = "10.0.2.3:53"
)

func Start(domains []string, stop <-chan struct{}) error {
	clean, err := NormalizeDomains(domains)
	if err != nil {
		return err
	}
	if err = LoopbackUp(); err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	router := NewRouter(slirpDevice, net.ParseIP(slirpGateway))
	filter := &Filter{Domains: clean, Upstream: slirpResolver, Granter: router}
	udp, err := net.ListenPacket("udp4", ListenAddress)
	if err != nil {
		return fmt.Errorf("listen for DNS: %w", err)
	}
	tcp, err := net.Listen("tcp4", ListenAddress)
	if err != nil {
		udp.Close()
		return fmt.Errorf("listen for DNS: %w", err)
	}
	go func() { _ = filter.ServeUDP(udp) }()
	go func() { _ = filter.ServeTCP(tcp) }()
	go func() { _ = router.Watch(stop) }()
	return nil
}
